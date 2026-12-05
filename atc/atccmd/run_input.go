package atccmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"github.com/concourse/concourse/atc/api/pipelinerunserver"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runinput"
	"github.com/concourse/concourse/atc/runs"
	"github.com/concourse/concourse/atc/worker/jetbridge"
	"github.com/concourse/concourse/skymarshal/skycmd"
)

func (cmd *RunCommand) validateRunInputSigningKey() error {
	cmd.runInputAuthority = nil
	if cmd.RunInputSigningKey == "" {
		return nil
	}
	if cmd.Kubernetes.Namespace == "" || !cmd.Kubernetes.OutputPlaneEnabled || !cmd.Kubernetes.OutputCaptureEnabled {
		return errors.New("--run-input-signing-key requires the Kubernetes output and capture planes")
	}
	readKey := func(path string) ([]byte, error) {
		file, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		return io.ReadAll(io.LimitReader(file, 33))
	}
	key, err := readKey(cmd.RunInputSigningKey)
	if err != nil {
		return fmt.Errorf("read Run input signing key: %w", err)
	}
	defer clear(key)
	if len(key) != 32 {
		return errors.New("Run input signing key must contain exactly 32 raw bytes")
	}
	for _, path := range []string{cmd.Kubernetes.HangarKey, cmd.Kubernetes.ArtifactDaemonResolveCapabilityKey} {
		if path == "" {
			continue
		}
		other, err := readKey(path)
		if err != nil {
			return fmt.Errorf("check Run input key separation: %w", err)
		}
		same := bytes.Equal(key, other)
		clear(other)
		if same {
			return errors.New("Run input signing key must differ from the Hangar key and the resolve capability key")
		}
	}
	cmd.runInputAuthority, err = runinput.NewAuthority(key, time.Now)
	return err
}

func (cmd *RunCommand) configureRunInputUploads(logger lager.Logger, conn db.DbConn, factory db.PipelineRunFactory, teams db.TeamFactory, source *jetbridge.OutputSource) error {
	cmd.runAdmitter = nil
	if cmd.runInputAuthority == nil {
		return nil
	}
	display, err := skycmd.NewSkyDisplayUserIdGenerator(cmd.DisplayUserIdPerConnector)
	if err != nil {
		return err
	}
	transport, err := cmd.credentialTransport(logger, source)
	if err != nil {
		return err
	}
	cmd.runAdmitter = runs.NewAdmitter(conn, factory, teams, display, cmd.customRoles)
	cmd.runAdmitter.SetOutputPlane(cmd.outputPlane())
	cmd.runAdmitter.SetSealedInputAuthority(cmd.runInputAuthority)
	cmd.runAdmitter.SetCredentialHandoffConfig(cmd.credentialHandoffConfig(transport))
	cmd.runAdmitter.SetInputUploadConfig(runs.InputUploadConfig{Source: func(ctx context.Context) (runs.InputUploadNode, error) {
		client, uid, err := source.ForInputUpload(ctx)
		return runs.InputUploadNode{UID: uid, Publisher: client}, err
	}})
	return nil
}

func (cmd *RunCommand) validateRunCredentialWorkerImages() error {
	for _, image := range cmd.RunCredentialWorkerImages {
		if err := runs.ValidateCredentialWorkerImage(image); err != nil {
			return fmt.Errorf("--run-credential-worker-image: %w", err)
		}
	}
	return nil
}

// execCredentialTransport execs the handoff helper every workload's worker
// image carries, at the socket every workload's template names (ADR-0007).
func execCredentialTransport(source *jetbridge.OutputSource) (*jetbridge.ExecCredentialTransport, error) {
	return jetbridge.NewExecCredentialTransport(source, "/usr/local/bin/jb-review-worker", "/dev/shm/jb-review/auth.sock")
}

// credentialTransport delivers a Run's credential by the transport its
// producer's pod has, and a web has exactly one of the two. The exec side
// exists where the source holds this web's exec transport, which is under the
// exec step runtime. The pull side exists under the job step runtime, which
// is also when the web serves the routes a step Job's pod pulls from. A start
// that needs the side this web lacks (a pod the other step runtime started)
// is refused by name.
func (cmd *RunCommand) credentialTransport(logger lager.Logger, source *jetbridge.OutputSource) (jetbridge.CredentialTransport, error) {
	transport := jetbridge.CredentialTransport{Logger: logger.Session("run-credential-delivery")}
	var err error
	if source.HasExecTransport() {
		if transport.Exec, err = execCredentialTransport(source); err != nil {
			return jetbridge.CredentialTransport{}, err
		}
	}
	if cmd.Kubernetes.StepRuntime == jetbridge.StepRuntimeJob {
		if transport.Pull, err = jetbridge.NewPullCredentialTransport(source, cmd.runCredentials()); err != nil {
			return jetbridge.CredentialTransport{}, err
		}
	}
	return transport, nil
}

// credentialHandoffConfig delivers only into the operator's pinned worker
// images. With none pinned, every handoff is refused.
func (cmd *RunCommand) credentialHandoffConfig(transport runs.CredentialTransport) runs.CredentialHandoffConfig {
	return runs.CredentialHandoffConfig{
		Transport: transport, Lifetime: runs.MaxCredentialSessionLifetime,
		WorkerImages: append([]string(nil), cmd.RunCredentialWorkerImages...),
	}
}

// pipelineRunServices is what the v2 routes admit and read through. The port
// is built with the output plane when detached inputs and credential handoff
// are configured; otherwise it is built here without them. The fallback is built
// over this boot's connection and not kept on cmd, so a later boot of the same
// command never serves through a closed one.
func (cmd *RunCommand) pipelineRunServices(conn db.DbConn, factory db.PipelineRunFactory, teams db.TeamFactory) pipelinerunserver.Services {
	admitter := cmd.runAdmitter
	if admitter == nil {
		if display, err := skycmd.NewSkyDisplayUserIdGenerator(cmd.DisplayUserIdPerConnector); err == nil {
			admitter = runs.NewAdmitter(conn, factory, teams, display, cmd.customRoles)
			admitter.SetOutputPlane(cmd.outputPlane())
		}
	}
	return pipelinerunserver.Services{Results: cmd.runResultReader, Admitter: admitter, HangarOutput: cmd.outputPlane()}
}

// outputPlane reports whether this web has a Hangar output plane, which every
// Run's admission needs.
func (cmd *RunCommand) outputPlane() bool {
	return cmd.Kubernetes.OutputPlaneEnabled
}
