package hijacker_test

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/tedsuo/rata"

	"github.com/gorilla/websocket"
	"github.com/onsi/gomega/gbytes"
	"github.com/onsi/gomega/ghttp"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/fly/commands/internal/hijacker"
)

var _ = Describe("Hijacker", func() {
	// Other functionality tested through the hijack command integration test.

	upgrader := websocket.Upgrader{}

	wasPingedHandler := func(id string, didHijack chan<- struct{}, didGetPinged chan<- struct{}) http.HandlerFunc {
		return ghttp.CombineHandlers(
			ghttp.VerifyRequest("GET", fmt.Sprintf("/api/v1/teams/some-team/containers/%s/hijack", id)),
			func(w http.ResponseWriter, r *http.Request) {
				defer GinkgoRecover()

				close(didHijack)
				conn, err := upgrader.Upgrade(w, r, nil)
				Expect(err).NotTo(HaveOccurred())

				defer conn.Close()

				conn.SetPingHandler(func(data string) error {
					conn.WriteControl(websocket.CloseMessage, []byte{}, time.Now().Add(time.Second))
					close(didGetPinged)
					return nil
				})

				for {
					_, _, err := conn.ReadMessage()
					if err != nil {
						break
					}
				}

			},
		)
	}

	var (
		server *ghttp.Server

		didHijack  chan struct{}
		didGetPing chan struct{}
	)

	BeforeEach(func() {
		didHijack = make(chan struct{})
		didGetPing = make(chan struct{})

		server = ghttp.NewServer()
	})

	AfterEach(func() {
		server.Close()
	})

	Describe("keeping the connection alive", func() {
		BeforeEach(func() {
			server.AppendHandlers(wasPingedHandler("hello", didHijack, didGetPing))
		})

		It("sends the occasional ping", func() {
			tlsConfig := &tls.Config{
				InsecureSkipVerify: true,
			}

			reqGenerator := rata.NewRequestGenerator(server.URL(), atc.Routes)

			inputs := make(chan atc.HijackInput, 1)
			stdout := gbytes.NewBuffer()
			stderr := gbytes.NewBuffer()
			ctx := context.Background()

			h := hijacker.New(tlsConfig, reqGenerator, nil)
			_, _, err := h.Hijack(ctx, "some-team", "hello", atc.HijackProcessSpec{
				Path: "/bin/echo",
				Args: []string{"hello", "world"},
			}, hijacker.ProcessIO{
				In:  inputs,
				Out: stdout,
				Err: stderr,
			})

			h.SetHeartbeatInterval(100 * time.Millisecond)

			Expect(err).ShouldNot(HaveOccurred())
			Expect(didHijack).To(BeClosed())
			Eventually(didGetPing).Should(BeClosed())
		})
	})

	Describe("a hijack that never becomes a session", func() {
		hijack := func(target string) error {
			h := hijacker.New(&tls.Config{InsecureSkipVerify: true}, rata.NewRequestGenerator(target, atc.Routes), nil)
			_, _, err := h.Hijack(context.Background(), "some-team", "hello", atc.HijackProcessSpec{Path: "sh"}, hijacker.ProcessIO{
				In:  make(chan atc.HijackInput, 1),
				Out: gbytes.NewBuffer(),
				Err: gbytes.NewBuffer(),
			})
			return err
		}

		It("reports a plain-text refusal as the server wrote it", func() {
			server.AppendHandlers(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "intercept refused:\n  do this instead", http.StatusConflict)
			})

			Expect(hijack(server.URL())).To(MatchError("409 Conflict: intercept refused:\n  do this instead"))
		})

		It("reports only the status of a refusal that is not plain text", func() {
			server.AppendHandlers(ghttp.RespondWith(http.StatusBadGateway, "<html>a proxy's page</html>", http.Header{"Content-Type": {"text/html"}}))

			Expect(hijack(server.URL())).To(MatchError("502 Bad Gateway websocket: bad handshake"))
		})

		It("reports only the status of a refusal with no body", func() {
			server.AppendHandlers(ghttp.RespondWith(http.StatusNotFound, nil))

			Expect(hijack(server.URL())).To(MatchError("404 Not Found websocket: bad handshake"))
		})

		It("reports the dial's own error when nothing answers", func() {
			unreachable := server.URL()
			server.Close()

			Expect(hijack(unreachable)).To(MatchError(ContainSubstring("connection refused")))
		})
	})
})
