package commands

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"text/tabwriter"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/fly/commands/internal/flaghelpers"
	"github.com/concourse/concourse/fly/rc"
	"github.com/concourse/concourse/go-concourse/concourse"
)

// landingQueueClient is what the landing queue commands need of a team.
type landingQueueClient interface {
	SetLandingQueue(queueName string, config []byte) (bool, error)
	SubmitLanding(queueName string, submission atc.LandingSubmission) (bool, error)
	LandingQueue(queueName string) (atc.LandingQueueStatus, bool, error)
	ResumeLandingQueue(queueName string) (bool, error)
	EjectLandingEntry(queueName, entryID, reason string) (atc.LandingEjection, error)
}

// SetLandingQueueCommand sets a team's landing queue from its YAML (ADR-0011).
type SetLandingQueueCommand struct {
	Queue  string               `short:"q" long:"queue" required:"true" description:"Name of the landing queue"`
	Config atc.PathFlag         `short:"c" long:"config" required:"true" description:"Landing queue configuration file, \"-\" stands for stdin"`
	Team   flaghelpers.TeamFlag `long:"team" description:"Name of the team the queue belongs to, if different from the target default"`
}

func (command *SetLandingQueueCommand) Execute([]string) error {
	team, err := loadTeam(command.Team)
	if err != nil {
		return err
	}
	return command.run(team, os.Stdin, os.Stdout)
}

func (command *SetLandingQueueCommand) run(client landingQueueClient, stdin io.Reader, out io.Writer) error {
	var body []byte
	var err error
	if string(command.Config) == "-" {
		body, err = io.ReadAll(stdin)
	} else {
		body, err = os.ReadFile(string(command.Config))
	}
	if err != nil {
		return err
	}
	if _, err := atc.ParseLandingQueueConfig(body); err != nil {
		return err
	}
	created, err := client.SetLandingQueue(command.Queue, body)
	if err != nil {
		return err
	}
	if created {
		fmt.Fprintf(out, "landing queue %q created\n", command.Queue)
	} else {
		fmt.Fprintf(out, "landing queue %q updated\n", command.Queue)
	}
	return nil
}

// LandCommand submits a commit to a landing queue: it pushes the commit to
// the queue's submit ref with the user's own git, so the compose step can
// reach it, then submits the entry. The queue never squashes: every commit
// reachable from it and not from the trunk lands as its own commit.
type LandCommand struct {
	Queue  string               `short:"q" long:"queue" required:"true" description:"Name of the landing queue"`
	ID     string               `long:"id" description:"Entry id (one ref component); the commit's short sha when omitted"`
	Repo   string               `long:"repo" default:"." description:"Local repository holding the commit"`
	Remote string               `long:"remote" default:"origin" description:"Remote to push the submit ref to"`
	Team   flaghelpers.TeamFlag `long:"team" description:"Name of the team the queue belongs to, if different from the target default"`
	Args   struct {
		Commit string `positional-arg-name:"commit" description:"Commit or ref to land, with every commit before it that is not on the trunk (default HEAD)"`
	} `positional-args:"yes"`
}

func (command *LandCommand) Execute([]string) error {
	team, err := loadTeam(command.Team)
	if err != nil {
		return err
	}
	return command.run(team, os.Stdout)
}

func (command *LandCommand) run(client landingQueueClient, out io.Writer) error {
	ref := command.Args.Commit
	if ref == "" {
		ref = "HEAD"
	}
	sha, err := gitOutput(command.Repo, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return fmt.Errorf("resolve %s: %w", ref, err)
	}
	id := command.ID
	if id == "" {
		id = sha[:12]
	}
	if !atc.ValidLandingEntryID(id) {
		return fmt.Errorf("entry id %q is not one safe ref component", id)
	}
	if err := pushSubmitRef(command.Repo, command.Remote, id, sha); err != nil {
		return err
	}
	created, err := client.SubmitLanding(command.Queue, atc.LandingSubmission{ID: id, Commit: sha})
	if err != nil {
		return err
	}
	if created {
		fmt.Fprintf(out, "submitted %s as %s to landing queue %q\n", sha, id, command.Queue)
	} else {
		fmt.Fprintf(out, "%s is already queued as %s in landing queue %q\n", sha, id, command.Queue)
	}
	return nil
}

// pushSubmitRef creates the entry's submit ref on the remote at sha. It never
// moves an existing submit ref: the compose and land Runs refuse a ref that is
// not at the queued entry's commit, so a re-submission refused by the server
// must not have moved it first. The lease makes the push create-only, and a
// ref already at sha is the same submission run again, which changes nothing.
func pushSubmitRef(repo, remote, id, sha string) error {
	submitRef := "refs/queue/submit/" + id
	_, pushErr := gitOutput(repo, "push", "--quiet", "--no-follow-tags", "--force-with-lease="+submitRef+":", "--", remote, sha+":"+submitRef)
	if pushErr == nil {
		return nil
	}
	listed, err := gitOutput(repo, "ls-remote", "--", remote, submitRef)
	if err != nil {
		return fmt.Errorf("push %s: %w", submitRef, pushErr)
	}
	for _, line := range strings.Split(listed, "\n") {
		current, name, ok := strings.Cut(line, "\t")
		if !ok || name != submitRef {
			continue
		}
		if current == sha {
			return nil
		}
		return fmt.Errorf("entry id %q is taken: %s is at %s, not %s; choose another id", id, submitRef, current, sha)
	}
	return fmt.Errorf("push %s: %w", submitRef, pushErr)
}

// LandingQueueCommand prints a landing queue's entries and the state of its
// landings.
type LandingQueueCommand struct {
	Queue string               `short:"q" long:"queue" required:"true" description:"Name of the landing queue"`
	Team  flaghelpers.TeamFlag `long:"team" description:"Name of the team the queue belongs to, if different from the target default"`
	JSON  bool                 `long:"json" description:"Print the queue as JSON"`
}

func (command *LandingQueueCommand) Execute([]string) error {
	team, err := loadTeam(command.Team)
	if err != nil {
		return err
	}
	return command.run(team, os.Stdout)
}

func (command *LandingQueueCommand) run(client landingQueueClient, out io.Writer) error {
	status, found, err := client.LandingQueue(command.Queue)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("landing queue %q not found", command.Queue)
	}
	if command.JSON {
		body, err := json.MarshalIndent(status, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, string(body))
		return err
	}
	fmt.Fprintf(out, "landing queue %s: %s on %s\n", status.Name, status.Config.Trunk, status.Config.Repository)
	if len(status.Config.Gates) > 0 {
		gates := make([]string, 0, len(status.Config.Gates))
		for _, gate := range status.Config.Gates {
			gates = append(gates, gate.Template)
		}
		fmt.Fprintf(out, "gates: %s\n", strings.Join(gates, ", "))
	}
	if status.Paused {
		fmt.Fprintf(out, "paused: %s\n", status.PauseReason)
		fmt.Fprintf(out, "resume with: fly resume-landing-queue -q %s\n", status.Name)
		for _, entry := range status.Entries {
			for _, gate := range entry.Gates {
				if entry.State == atc.LandingEntryInFlight && gate.Verdict == atc.LandingGateNoVerdict {
					fmt.Fprintf(out, "or, if its gate can never give a verdict, eject it: fly eject-landing-entry -q %s --id %s\n", status.Name, entry.ID)
					break
				}
			}
		}
	}
	if status.FailedLands > 0 {
		fmt.Fprintf(out, "failed landings in a row: %d (last: %s)\n", status.FailedLands, status.LastError)
	}
	table := tabwriter.NewWriter(out, 0, 8, 2, ' ', 0)
	fmt.Fprintln(table, "id\tcommit\tstate\tcompose\tland\treason")
	for _, entry := range status.Entries {
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n", entry.ID, entry.Commit[:12], entry.State, runNumber(entry.ComposeRun), runNumber(entry.LandRun), entry.SettleReason)
	}
	if err := table.Flush(); err != nil {
		return err
	}
	// The gates of every entry in flight: each gate's latest Run and verdict.
	gated := false
	for _, entry := range status.Entries {
		if entry.State == atc.LandingEntryInFlight && len(entry.Gates) > 0 {
			gated = true
		}
	}
	if !gated {
		return nil
	}
	fmt.Fprintln(out)
	table = tabwriter.NewWriter(out, 0, 8, 2, ' ', 0)
	fmt.Fprintln(table, "entry\tgate\trun\tverdict\tattempts\tlast")
	for _, entry := range status.Entries {
		if entry.State != atc.LandingEntryInFlight {
			continue
		}
		for _, gate := range entry.Gates {
			fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%d\t%s\n", entry.ID, gate.Template, runNumber(gate.Run), gate.Verdict, gate.Attempts, gate.LastError)
		}
	}
	return table.Flush()
}

// ResumeLandingQueueCommand clears a landing queue paused on a gate that gave
// no verdict twice in a row; that gate gets a fresh Run.
type ResumeLandingQueueCommand struct {
	Queue string               `short:"q" long:"queue" required:"true" description:"Name of the landing queue"`
	Team  flaghelpers.TeamFlag `long:"team" description:"Name of the team the queue belongs to, if different from the target default"`
}

func (command *ResumeLandingQueueCommand) Execute([]string) error {
	team, err := loadTeam(command.Team)
	if err != nil {
		return err
	}
	return command.run(team, os.Stdout)
}

func (command *ResumeLandingQueueCommand) run(client landingQueueClient, out io.Writer) error {
	resumed, err := client.ResumeLandingQueue(command.Queue)
	if errors.Is(err, concourse.ErrLandingQueueNotFound) {
		return fmt.Errorf("landing queue %q not found", command.Queue)
	}
	if err != nil {
		return err
	}
	if resumed {
		fmt.Fprintf(out, "resumed landing queue %q\n", command.Queue)
	} else {
		fmt.Fprintf(out, "landing queue %q is not paused\n", command.Queue)
	}
	return nil
}

// EjectLandingEntryCommand settles a queued or in-flight entry as ejected,
// naming who asked and why. Its compose or gate Runs are asked to stop, and a
// queue paused on one of its gates resumes: the way out for a candidate whose
// gate can never give a verdict, where resuming would only pause again.
type EjectLandingEntryCommand struct {
	Queue  string               `short:"q" long:"queue" required:"true" description:"Name of the landing queue"`
	ID     string               `long:"id" required:"true" description:"Id of the entry to eject"`
	Reason string               `short:"r" long:"reason" description:"Why, recorded in the entry's settle record"`
	Team   flaghelpers.TeamFlag `long:"team" description:"Name of the team the queue belongs to, if different from the target default"`
}

func (command *EjectLandingEntryCommand) Execute([]string) error {
	team, err := loadTeam(command.Team)
	if err != nil {
		return err
	}
	return command.run(team, os.Stdout)
}

func (command *EjectLandingEntryCommand) run(client landingQueueClient, out io.Writer) error {
	ejection, err := client.EjectLandingEntry(command.Queue, command.ID, command.Reason)
	if errors.Is(err, concourse.ErrLandingEntryNotFound) {
		return fmt.Errorf("landing queue %q has no entry %q", command.Queue, command.ID)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "ejected %q from landing queue %q\n", command.ID, command.Queue)
	if ejection.CancelledRuns > 0 {
		fmt.Fprintf(out, "asked %d of its Runs to stop\n", ejection.CancelledRuns)
	}
	if ejection.Resumed {
		fmt.Fprintf(out, "resumed landing queue %q, which was paused on it\n", command.Queue)
	}
	return nil
}

func runNumber(n int) string {
	if n == 0 {
		return "-"
	}
	return fmt.Sprintf("#%d", n)
}

func loadTeam(flag flaghelpers.TeamFlag) (landingQueueClient, error) {
	target, err := rc.LoadTarget(Fly.Target, Fly.Verbose)
	if err != nil {
		return nil, err
	}
	if err := target.Validate(); err != nil {
		return nil, err
	}
	return flag.LoadTeam(target)
}

// gitOutput runs one git command in the repository with the user's own
// environment, so their credentials and remotes apply, and returns its
// trimmed stdout.
func gitOutput(repo string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr, cmd.Stdin = &stdout, &stderr, nil
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return "", err
		}
		return "", errors.New(msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}
