package commands

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/go-concourse/concourse"
	"github.com/jessevdk/go-flags"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// recordingLandingClient records what the commands asked of the team.
type recordingLandingClient struct {
	configs     [][]byte
	submissions []atc.LandingSubmission
	created     bool
	status      atc.LandingQueueStatus
	found       bool
	resumed     bool
	resumes     []string
	ejection    atc.LandingEjection
	ejects      [][3]string
	err         error
}

func (c *recordingLandingClient) EjectLandingEntry(queue, entry, reason string) (atc.LandingEjection, error) {
	c.ejects = append(c.ejects, [3]string{queue, entry, reason})
	return c.ejection, c.err
}

func (c *recordingLandingClient) ResumeLandingQueue(name string) (bool, error) {
	c.resumes = append(c.resumes, name)
	return c.resumed, c.err
}

func (c *recordingLandingClient) SetLandingQueue(_ string, config []byte) (bool, error) {
	c.configs = append(c.configs, config)
	return c.created, c.err
}

func (c *recordingLandingClient) SubmitLanding(_ string, submission atc.LandingSubmission) (bool, error) {
	c.submissions = append(c.submissions, submission)
	return c.created, c.err
}

func (c *recordingLandingClient) LandingQueue(string) (atc.LandingQueueStatus, bool, error) {
	return c.status, c.found, c.err
}

func git(dir string, args ...string) string {
	GinkgoHelper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test")
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), string(out))
	return strings.TrimSpace(string(out))
}

var _ = Describe("The landing queue commands", func() {
	It("register set-landing-queue, land, landing-queue, resume-landing-queue and eject-landing-entry", func() {
		for _, name := range []string{"set-landing-queue", "land", "landing-queue", "resume-landing-queue", "eject-landing-entry"} {
			parser := flags.NewParser(&FlyCommand{}, flags.HelpFlag)
			_, err := parser.ParseArgs([]string{name, "--help"})
			Expect(err).To(MatchError(ContainSubstring("[" + name + " command options]")))
		}
	})

	It("set-landing-queue refuses a config with an unknown key before sending it, and reports created or updated", func() {
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "queue.yml")
		Expect(os.WriteFile(path, []byte("repository: https://r\ntrunk: core\ncompose: c\nland: l\nbranch: x\n"), 0o644)).To(Succeed())
		client := &recordingLandingClient{created: true}
		command := &SetLandingQueueCommand{Queue: "trunk", Config: atc.PathFlag(path)}
		err := command.run(client, nil, &bytes.Buffer{})
		Expect(err).To(MatchError(ContainSubstring("branch")))
		Expect(client.configs).To(BeEmpty())

		Expect(os.WriteFile(path, []byte("repository: https://r\ntrunk: core\ncompose: c\nland: l\n"), 0o644)).To(Succeed())
		out := &bytes.Buffer{}
		Expect(command.run(client, nil, out)).To(Succeed())
		Expect(client.configs).To(HaveLen(1))
		Expect(out.String()).To(ContainSubstring(`landing queue "trunk" created`))
	})

	It("land pushes the commit to the queue's submit ref with the user's git, then submits the entry", func() {
		root := GinkgoT().TempDir()
		remote := filepath.Join(root, "remote.git")
		work := filepath.Join(root, "work")
		git(root, "init", "-q", "--bare", "-b", "core", remote)
		git(root, "clone", "-q", remote, work)
		Expect(os.WriteFile(filepath.Join(work, "a.txt"), []byte("a\n"), 0o644)).To(Succeed())
		git(work, "add", "a.txt")
		git(work, "commit", "-q", "-m", "a")
		sha := git(work, "rev-parse", "HEAD")

		client := &recordingLandingClient{created: true}
		command := &LandCommand{Queue: "trunk", Repo: work, Remote: "origin"}
		out := &bytes.Buffer{}
		Expect(command.run(client, out)).To(Succeed())
		Expect(client.submissions).To(Equal([]atc.LandingSubmission{{ID: sha[:12], Commit: sha}}))
		Expect(git(remote, "rev-parse", "refs/queue/submit/"+sha[:12])).To(Equal(sha))
		Expect(out.String()).To(ContainSubstring("submitted " + sha))

		named := &LandCommand{Queue: "trunk", Repo: work, Remote: "origin", ID: "fix-1"}
		named.Args.Commit = "HEAD"
		Expect(named.run(client, out)).To(Succeed())
		Expect(git(remote, "rev-parse", "refs/queue/submit/fix-1")).To(Equal(sha))

		bad := &LandCommand{Queue: "trunk", Repo: work, ID: "a/b"}
		Expect(bad.run(client, out)).To(MatchError(ContainSubstring("safe ref component")))
		Expect(client.submissions).To(HaveLen(2))
	})

	It("land never moves an entry's submit ref: a fixup under a queued id is refused before it is pushed or submitted", func() {
		root := GinkgoT().TempDir()
		remote := filepath.Join(root, "remote.git")
		work := filepath.Join(root, "work")
		git(root, "init", "-q", "--bare", "-b", "core", remote)
		git(root, "clone", "-q", remote, work)
		Expect(os.WriteFile(filepath.Join(work, "a.txt"), []byte("a\n"), 0o644)).To(Succeed())
		git(work, "add", "a.txt")
		git(work, "commit", "-q", "-m", "a")
		first := git(work, "rev-parse", "HEAD")

		client := &recordingLandingClient{created: true}
		command := &LandCommand{Queue: "trunk", Repo: work, Remote: "origin", ID: "fix-1"}
		Expect(command.run(client, &bytes.Buffer{})).To(Succeed())
		Expect(git(remote, "rev-parse", "refs/queue/submit/fix-1")).To(Equal(first))

		// The same commit again changes nothing and is still submitted.
		client.created = false
		out := &bytes.Buffer{}
		Expect(command.run(client, out)).To(Succeed())
		Expect(out.String()).To(ContainSubstring("is already queued as fix-1"))
		Expect(client.submissions).To(HaveLen(2))

		// A fixup on top fast-forwards, so a plain push would move the ref;
		// the server would then refuse the id, leaving the queued entry's
		// compose and land Runs failing their ref check.
		Expect(os.WriteFile(filepath.Join(work, "a.txt"), []byte("a fixup\n"), 0o644)).To(Succeed())
		git(work, "commit", "-q", "-am", "fixup")
		second := git(work, "rev-parse", "HEAD")
		client.err = fmt.Errorf("%w: entry %q is already queued or settled for another commit", concourse.ErrLandingEntryConflict, "fix-1")
		err := command.run(client, &bytes.Buffer{})
		Expect(git(remote, "rev-parse", "refs/queue/submit/fix-1")).To(Equal(first), "the refused re-submission moved the queued entry's submit ref")
		Expect(err).To(MatchError(ContainSubstring("refs/queue/submit/fix-1 is at " + first + ", not " + second + "; choose another id")))
		Expect(client.submissions).To(HaveLen(2))
	})

	It("landing-queue prints the entries with their Runs and the failed landings", func() {
		client := &recordingLandingClient{found: true, status: atc.LandingQueueStatus{
			Name: "trunk", Config: atc.LandingQueueConfig{Repository: "r", Trunk: "core"},
			Entries: []atc.LandingEntry{
				{ID: "fix-1", Commit: strings.Repeat("a", 40), State: atc.LandingEntryLanded, ComposeRun: 3, LandRun: 2, SettleReason: "landed by Run 2"},
				{ID: "fix-2", Commit: strings.Repeat("b", 40), State: atc.LandingEntryQueued},
			},
			FailedLands: 2, LastError: "push refused",
		}}
		out := &bytes.Buffer{}
		Expect((&LandingQueueCommand{Queue: "trunk"}).run(client, out)).To(Succeed())
		Expect(out.String()).To(ContainSubstring("failed landings in a row: 2 (last: push refused)"))
		Expect(out.String()).To(MatchRegexp(`fix-1\s+aaaaaaaaaaaa\s+landed\s+#3\s+#2\s+landed by Run 2`))
		Expect(out.String()).To(MatchRegexp(`fix-2\s+bbbbbbbbbbbb\s+queued\s+-\s+-`))

		missing := &recordingLandingClient{}
		Expect((&LandingQueueCommand{Queue: "trunk"}).run(missing, out)).To(MatchError(`landing queue "trunk" not found`))
	})

	It("resume-landing-queue reports a resumed queue, one that was not paused, and one that is not set", func() {
		client := &recordingLandingClient{resumed: true}
		out := &bytes.Buffer{}
		Expect((&ResumeLandingQueueCommand{Queue: "trunk"}).run(client, out)).To(Succeed())
		Expect(out.String()).To(Equal("resumed landing queue \"trunk\"\n"))
		Expect(client.resumes).To(Equal([]string{"trunk"}))

		out.Reset()
		Expect((&ResumeLandingQueueCommand{Queue: "trunk"}).run(&recordingLandingClient{}, out)).To(Succeed())
		Expect(out.String()).To(Equal("landing queue \"trunk\" is not paused\n"))

		missing := &recordingLandingClient{err: concourse.ErrLandingQueueNotFound}
		Expect((&ResumeLandingQueueCommand{Queue: "trunk"}).run(missing, out)).To(MatchError(`landing queue "trunk" not found`))
	})

	It("eject-landing-entry sends the reason, and reports the Runs it stopped and a queue it resumed", func() {
		client := &recordingLandingClient{ejection: atc.LandingEjection{CancelledRuns: 1, Resumed: true}}
		out := &bytes.Buffer{}
		Expect((&EjectLandingEntryCommand{Queue: "trunk", ID: "fix-1", Reason: "superseded"}).run(client, out)).To(Succeed())
		Expect(client.ejects).To(Equal([][3]string{{"trunk", "fix-1", "superseded"}}))
		Expect(out.String()).To(Equal("ejected \"fix-1\" from landing queue \"trunk\"\nasked 1 of its Runs to stop\nresumed landing queue \"trunk\", which was paused on it\n"))

		out.Reset()
		Expect((&EjectLandingEntryCommand{Queue: "trunk", ID: "fix-2"}).run(&recordingLandingClient{}, out)).To(Succeed())
		Expect(out.String()).To(Equal("ejected \"fix-2\" from landing queue \"trunk\"\n"))

		missing := &recordingLandingClient{err: concourse.ErrLandingEntryNotFound}
		Expect((&EjectLandingEntryCommand{Queue: "trunk", ID: "fix-3"}).run(missing, out)).To(MatchError(`landing queue "trunk" has no entry "fix-3"`))
	})
})
