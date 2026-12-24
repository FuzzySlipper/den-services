package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"slices"
	"strings"
	"syscall"
	"time"
)

// waitingNote marks a queued row on the board as one that needs nobody.
const waitingNote = "Starts by itself when its turn comes."

// waitingTTLSeconds is how long a place outlives a waiting job that died. The
// report's own TTL is the running job's and may be shorter than a renewal.
const waitingTTLSeconds = 180

// A job that may start out of turn says so in its external ID, so that nobody
// takes the places it goes before for abandoned. A row that keeps the next turn
// has the suffix as well.
const (
	outOfTurnPrefix = "out-of-turn-"
	holdSuffix      = "-keeps-next-turn"
)

// turnTiming is how patiently a waiting job watches its machine.
type turnTiming struct {
	Look     time.Duration // between two looks at the board
	Confirm  time.Duration // between the two looks that must both find the machine free
	Renew    time.Duration // between two renewals of the job's own place
	PassOver time.Duration // how long a free machine is kept for a silent place
	Silent   time.Duration // a place not renewed for this long is silent
}

// turnOptions change the rules for a job that cannot stand in line for long.
type turnOptions struct {
	Next    bool          // go before the places already booked, but not beside a running job
	MaxWait time.Duration // start after this long all the same; 0 waits for good
}

func defaultTurnTiming() turnTiming {
	return turnTiming{
		Look: 5 * time.Second, Confirm: 3 * time.Second, Renew: 30 * time.Second,
		PassOver: 2 * time.Minute, Silent: 150 * time.Second,
	}
}

// turnFinishedRows is how many finished rows a look reads beside the active
// ones: enough to see when the machine fell idle and who was passed over.
const turnFinishedRows = 50

// turnRow is the part of a work row the queue goes by.
type turnRow struct {
	ID         string     `json:"id"`
	ExternalID string     `json:"external_id"`
	State      string     `json:"state"`
	Title      string     `json:"title"`
	Owner      string     `json:"owner"`
	Stale      bool       `json:"stale"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	EndedAt    *time.Time `json:"ended_at"`
}

func (r turnRow) label() string { return fmt.Sprintf("%s: %s (%s)", r.State, r.Title, r.Owner) }

func (r turnRow) hold() bool { return strings.HasSuffix(r.ExternalID, holdSuffix) }

func (r turnRow) active() bool  { return r.State == "queued" || r.State == "running" }
func (r turnRow) running() bool { return r.State == "running" && !r.Stale }
func (r turnRow) waiting() bool { return r.State == "queued" && !r.Stale }

// busyUntil is when a job that ran and is over left the machine. A lost one
// counted until its heartbeat expired.
func (r turnRow) busyUntil() time.Time {
	switch {
	case r.StartedAt == nil || r.running():
		return time.Time{}
	case r.EndedAt != nil:
		return *r.EndedAt
	default:
		return r.ExpiresAt
	}
}

// overtook reports whether this job was booked behind the place, waited, and
// started in the order booked since the place was last renewed.
func (r turnRow) overtook(place turnRow) bool {
	return !strings.HasPrefix(r.ExternalID, outOfTurnPrefix) && r.StartedAt != nil && r.StartedAt.After(r.CreatedAt) && place.before(r) && r.StartedAt.After(place.UpdatedAt)
}

func (r turnRow) before(other turnRow) bool {
	if order := r.CreatedAt.Compare(other.CreatedAt); order != 0 {
		return order < 0
	}
	return r.ID < other.ID
}

// machineTurn waits for a machine in the order booked. Its place is a queued
// row of the ledger, and the same row becomes the running job, so nobody
// behind it ever sees the machine free in between. The board only records
// claims; every waiting job applies these rules for itself.
type machineTurn struct {
	client *ResourcesClient
	queued resourceWorkReport // the place
	job    resourceWorkReport // the same row once it is our turn
	// hold keeps the next turn for a job that goes before places booked
	// earlier. It is a row of its own that counts as running, which every
	// waiting job respects, whatever version it runs; the job's own row keeps
	// its true start. Each hold is a new row, for a finished one stays finished.
	hold    resourceWorkReport
	options turnOptions
	timing  turnTiming
	stderr  io.Writer

	booked     time.Time
	holdSent   bool    // the hold may be on the board, whether or not it answered
	held       turnRow // the hold on the board; no ID before it answered
	place      turnRow
	renewedAt  time.Time
	clockSkew  time.Duration   // the ledger's clock ahead of ours
	compiledAt time.Time       // when a sample last showed a build that nobody checked in
	announced  map[string]bool // places reported as passed over
	said       string
}

// errPlaceEnded means the row was checked out on the board while it waited.
var errPlaceEnded = errors.New("our place was checked out on the board, so the command does not start")

// runResourcesWaiting is "resources run --wait": book a place, wait for the
// turn, then run the command as resources run does.
func runResourcesWaiting(ctx context.Context, command []string, client *ResourcesClient, report resourceWorkReport, options turnOptions, timing turnTiming, stderr io.Writer) int {
	child := exec.CommandContext(ctx, command[0], command[1:]...)
	// runForwardingSignals handles cancellation after the command has started.
	child.Cancel = nil
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	if child.Err != nil {
		_, _ = fmt.Fprintf(stderr, "den-tool resources: %v\n", child.Err)
		return 127
	}
	report.State = "running"
	if options != (turnOptions{}) {
		report.ExternalID = outOfTurnPrefix + report.ExternalID
	}
	queued := report
	queued.State, queued.TTLSeconds = "queued", waitingTTLSeconds
	queued.Note = strings.TrimSpace(waitingNote + " " + report.Note)
	hold := report
	hold.TTLSeconds, hold.Resources = waitingTTLSeconds, []string{}
	hold.Title = "Keeps the next turn for: " + report.Title
	hold.Note = "Not a job: it starts when what runs now has ended."
	turn := &machineTurn{
		client: client, queued: queued, job: report, hold: hold, options: options, timing: timing, stderr: stderr,
		booked: time.Now(), announced: map[string]bool{},
	}
	err := turn.wait(ctx)
	turn.endHold(ctx)
	if err != nil {
		if ctx.Err() != nil {
			turn.leave(ctx, "Cancelled before its turn.")
			_, _ = fmt.Fprintln(stderr, "den-tool resources: cancelled before starting the command")
			return 130
		}
		_, _ = fmt.Fprintf(stderr, "den-tool resources: %v\n", err)
		return 1
	}
	turn.say("our turn after %s", time.Since(turn.booked).Round(time.Second))
	reporter := &workReporter{client: client, stderr: stderr}
	if turn.place.State == "running" {
		reporter.id = turn.place.ID
	}
	return runReportedCommand(ctx, child, reporter, report, nil)
}

// wait returns once the board shows our place as the running job. A board that
// does not answer keeps it waiting: nothing starts unseen on a machine that
// others are using. Only the longest wait ends that: the command then starts,
// and its row says so as soon as the board answers.
func (t *machineTurn) wait(ctx context.Context) error {
	for free := 0; ; {
		ahead, err := t.look(ctx)
		if err == nil && len(ahead) == 0 {
			free++
		}
		left := t.options.MaxWait - time.Since(t.booked)
		overdue := t.options.MaxWait > 0 && left <= 0
		if ctx.Err() == nil && !endsWait(err) && (free == 2 || overdue) {
			err = t.report(ctx, t.job)
			if err == nil || overdue && ctx.Err() == nil && !endsWait(err) {
				if free < 2 {
					t.say("waited for the longest time allowed, %s; starting all the same", t.options.MaxWait)
				}
				return nil
			}
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case endsWait(err):
			return err
		case err != nil:
			ahead = []string{fmt.Sprintf("the board, which does not answer (%v)", err)}
		}
		pause := t.timing.Confirm
		if len(ahead) > 0 {
			free, pause = 0, t.timing.Look
			if waiting := strings.Join(ahead, "; "); waiting != t.said {
				t.say("waiting for %s", waiting)
				t.said = waiting
			}
		}
		if t.options.MaxWait > 0 {
			pause = min(pause, left)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
	}
}

// endsWait reports an answer that waiting longer does not change.
func endsWait(err error) bool {
	var refused *ResourcesHTTPError
	return errors.Is(err, errPlaceEnded) || errors.As(err, &refused) && refused.StatusCode < http.StatusInternalServerError
}

// look renews the place when that is due and returns what is still ahead.
func (t *machineTurn) look(ctx context.Context) ([]string, error) {
	if time.Since(t.renewedAt) >= t.timing.Renew {
		if err := t.report(ctx, t.queued); err != nil {
			return nil, err
		}
		if t.held.ID != "" {
			if err := t.keepNext(ctx); err != nil {
				return nil, err
			}
		}
	}
	var ledger struct {
		Work []turnRow `json:"work"`
	}
	route := fmt.Sprintf("%s?host=%s&limit=%d", resourcesPath("work"), url.QueryEscape(t.queued.Host), turnFinishedRows)
	if err := t.get(ctx, route, &ledger); err != nil {
		return nil, err
	}
	for _, row := range ledger.Work {
		switch {
		case row.ID != t.place.ID:
		case !row.active():
			return nil, errPlaceEnded
		case row.Stale:
			t.renewedAt = time.Time{}
			return []string{"our own place, which expired and is renewed"}, nil
		}
	}
	now := time.Now().Add(t.clockSkew)
	kept := func(row turnRow) bool { return row.ID == t.held.ID && row.active() }
	if t.held.ID != "" && !slices.ContainsFunc(ledger.Work, kept) {
		t.say("the next turn was taken from us on the board; waiting in the order booked")
		t.held, t.holdSent, t.options.Next = turnRow{}, false, false
	}
	ahead := t.ahead(ledger.Work, now)
	if t.options.Next {
		var err error
		if ahead, err = t.aheadOfNext(ctx, ledger.Work, now); err != nil {
			return nil, err
		}
	}
	if len(ahead) > 0 {
		return ahead, nil
	}
	compiler, err := t.compiler(ctx)
	if err != nil || compiler == "" {
		return nil, err
	}
	t.compiledAt = now
	return []string{"a build that is not on the board: " + compiler}, nil
}

// report books or renews the place, or turns it into the running job: the
// external ID names one row. The board leaves a finished row as it is, so only
// its answer says whether the place is still ours.
func (t *machineTurn) report(ctx context.Context, report resourceWorkReport) error {
	body, err := postJSON(ctx, t.client, resourcesPath("work"), report)
	if err != nil {
		return err
	}
	var place turnRow
	if err := json.Unmarshal(body, &place); err != nil {
		return fmt.Errorf("decode our place: %w", err)
	}
	if place.State != report.State {
		return errPlaceEnded
	}
	if place.ID != t.place.ID {
		t.say("place %s on %s", place.ID, report.Host)
	}
	t.place, t.renewedAt = place, time.Now()
	t.clockSkew = place.UpdatedAt.Sub(t.renewedAt)
	return nil
}

// ahead lists the running jobs and the places booked before ours. A silent
// place loses its turn when the machine has been free for a while without its
// holder starting, or when a job behind it has already passed it over, so that
// each abandoned place costs that time once. A renewal gives the turn back.
func (t *machineTurn) ahead(rows []turnRow, now time.Time) []string {
	rows = slices.Clone(rows)
	slices.SortFunc(rows, func(a, b turnRow) int { return a.CreatedAt.Compare(b.CreatedAt) })
	var running, queued []string
	busyUntil := t.compiledAt
	for _, row := range rows {
		if row.running() {
			running = append(running, row.label())
			busyUntil = now
		} else if left := row.busyUntil(); left.After(busyUntil) {
			busyUntil = left
		}
	}
	free := now.Sub(busyUntil) >= t.timing.PassOver
	for _, row := range rows {
		if !row.waiting() || !row.before(t.place) {
			continue
		}
		silent := now.Sub(row.UpdatedAt) >= t.timing.Silent
		if silent && (free || slices.ContainsFunc(rows, func(other turnRow) bool { return other.overtook(row) })) {
			if !t.announced[row.ID] {
				t.announced[row.ID] = true
				t.say("passing over %s: nobody started it on a free machine", row.label())
			}
			continue
		}
		queued = append(queued, row.label())
	}
	return append(running, queued...)
}

// aheadOfNext lists what a job waits for that takes the next turn: the running
// jobs, holds from before its own, and one waiting job when the last turn was
// its owner's. While it owes that turn, neither its hold nor its place may
// stand before the other job, which goes by the order booked.
func (t *machineTurn) aheadOfNext(ctx context.Context, rows []turnRow, now time.Time) ([]string, error) {
	var running []string
	kept := false
	for _, row := range rows {
		switch {
		case !row.running():
		case t.holdSent && row.ExternalID == t.hold.ExternalID:
			kept = t.held.ID != ""
		case !row.hold() || t.held.ID == "" || row.before(t.held):
			running = append(running, row.label())
		}
	}
	if owed, ok := t.owedTurn(rows, now); ok {
		t.endHold(ctx)
		if t.place.before(owed) {
			if err := t.bookAgain(ctx); err != nil {
				return nil, err
			}
		}
		return append(running, "one waiting job, since the last turn was ours too: "+owed.label()), nil
	}
	if kept {
		return running, nil
	}
	if err := t.keepNext(ctx); err != nil {
		return nil, err
	}
	return append(running, "whatever is starting just now"), nil
}

// owedTurn finds the first live place of someone else when the last job to
// start on the machine was our owner's. Only one owner at a time can owe a
// turn, so no two jobs let each other go first.
func (t *machineTurn) owedTurn(rows []turnRow, now time.Time) (turnRow, bool) {
	var last, first turnRow
	for _, row := range rows {
		switch {
		case row.hold():
		case row.StartedAt != nil:
			if last.StartedAt == nil || row.StartedAt.After(*last.StartedAt) || row.StartedAt.Equal(*last.StartedAt) && row.ID > last.ID {
				last = row
			}
		case row.Owner != t.queued.Owner && row.waiting() && now.Sub(row.UpdatedAt) < t.timing.Silent:
			if first.ID == "" || row.before(first) {
				first = row
			}
		}
	}
	return first, first.ID != "" && last.StartedAt != nil && last.Owner == t.queued.Owner
}

// bookAgain gives our place up for a new one behind all others.
func (t *machineTurn) bookAgain(ctx context.Context) error {
	t.leave(ctx, "Booked again, to let one waiting job go first.")
	t.queued.ExternalID = outOfTurnPrefix + randomID()
	t.job.ExternalID = t.queued.ExternalID
	t.place, t.renewedAt = turnRow{}, time.Time{}
	return t.report(ctx, t.queued)
}

// keepNext books or renews the row that keeps the next turn. Someone who
// checks it out on the board sends the job back to the order booked.
func (t *machineTurn) keepNext(ctx context.Context) error {
	if !t.holdSent {
		t.hold.ExternalID, t.holdSent = outOfTurnPrefix+randomID()+holdSuffix, true
	}
	body, err := postJSON(ctx, t.client, resourcesPath("work"), t.hold)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, &t.held); err != nil {
		return fmt.Errorf("decode the kept turn: %w", err)
	}
	return nil
}

// endHold gives the kept turn back, or away to our own job.
func (t *machineTurn) endHold(ctx context.Context) {
	if !t.holdSent {
		return
	}
	ended := t.hold
	ended.State, ended.Note = "completed", "Not a job: the wait for the turn is over."
	if _, err := postJSON(context.WithoutCancel(ctx), t.client, resourcesPath("work"), ended); err != nil {
		_, _ = fmt.Fprintf(t.stderr, "resource-board: the kept turn could not be given back (%v); it expires by itself\n", err)
	}
	t.held, t.holdSent = turnRow{}, false
}

// compiler names a compiler or linker in the machine's latest sample: a build
// that nobody put on the board. An old sample says nothing.
func (t *machineTurn) compiler(ctx context.Context) (string, error) {
	var state struct {
		Hosts []struct {
			ID        string `json:"id"`
			Stale     bool   `json:"stale"`
			Telemetry *struct {
				Processes []struct {
					Command string `json:"command"`
				} `json:"processes"`
			} `json:"telemetry"`
		} `json:"hosts"`
	}
	if err := t.get(ctx, resourcesPath("state")+"?work_limit=1", &state); err != nil {
		return "", err
	}
	for _, host := range state.Hosts {
		if host.ID != t.queued.Host || host.Stale || host.Telemetry == nil {
			continue
		}
		for _, process := range host.Telemetry.Processes {
			if name := programName(process.Command); slices.Contains([]string{"rustc", "cl", "link"}, name) {
				return name, nil
			}
		}
	}
	return "", nil
}

// programName is the bare name of the program a command line starts.
func programName(commandLine string) string {
	program, quoted := strings.CutPrefix(commandLine, `"`)
	if quoted {
		program, _, _ = strings.Cut(program, `"`)
	} else {
		program, _, _ = strings.Cut(program, " ")
	}
	program = strings.ToLower(path.Base(strings.ReplaceAll(program, `\`, "/")))
	return strings.TrimSuffix(program, ".exe")
}

func (t *machineTurn) get(ctx context.Context, route string, into any) error {
	body, err := t.client.Do(ctx, http.MethodGet, route, nil)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("decode %s: %w", route, err)
	}
	return nil
}

// leave gives the place up, so that nobody waits for it to expire. It names
// the row by its external ID: the answer to the booking may still be under way.
func (t *machineTurn) leave(ctx context.Context, note string) {
	report := t.queued
	report.State, report.Note = "cancelled", note
	if _, err := postJSON(context.WithoutCancel(ctx), t.client, resourcesPath("work"), report); err != nil {
		_, _ = fmt.Fprintf(t.stderr, "resource-board: check-out could not be saved (%v); the place expires by itself\n", err)
	}
}

func (t *machineTurn) say(format string, args ...any) {
	_, _ = fmt.Fprintf(t.stderr, "den-tool resources: %s %s\n", time.Now().Format(time.TimeOnly), fmt.Sprintf(format, args...))
}

// cancelOnSignals is cancelled by the signals that stop a waiting job.
func cancelOnSignals() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}
