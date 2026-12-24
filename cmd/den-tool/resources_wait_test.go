package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// ledgerRow is a work row of the fake ledger, in the service's JSON shape.
type ledgerRow struct {
	ID         string     `json:"id"`
	Host       string     `json:"host"`
	ExternalID string     `json:"external_id"`
	State      string     `json:"state"`
	Title      string     `json:"title"`
	Owner      string     `json:"owner"`
	Note       string     `json:"note"`
	Stale      bool       `json:"stale"`
	TTLSeconds float64    `json:"ttl_seconds"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	EndedAt    *time.Time `json:"ended_at"`

	history []string
}

func (r *ledgerRow) enter(state string, at time.Time) {
	r.State = state
	if state == "running" && r.StartedAt == nil {
		r.StartedAt = &at
	}
	if state != "queued" && state != "running" && r.EndedAt == nil {
		r.EndedAt = &at
	}
}

// fakeLedger keeps rows as the Resources service does: a repeated external ID
// updates its row, and finished rows stay finished.
type fakeLedger struct {
	mu        sync.Mutex
	rows      []*ledgerRow
	processes []string
	failing   bool
	looks     int                   // how often a job found nothing ahead and looked at the machine
	onRunning func(*ledgerRow) bool // called before a row turns to running; false fails the request
	onHold    func()                // called when a kept turn is on the board, before the answer
}

func newFakeLedger(t *testing.T) (*fakeLedger, *ResourcesClient) {
	t.Helper()
	ledger := &fakeLedger{}
	server := httptest.NewServer(ledger)
	t.Cleanup(server.Close)
	client, err := NewResourcesClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return ledger, client
}

func (l *fakeLedger) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failing {
		http.Error(w, "restarting", http.StatusBadGateway)
		return
	}
	id, one := strings.CutPrefix(r.URL.Path, "/v1/resources/work/")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/resources/work":
		rows := []*ledgerRow{}
		for _, row := range l.rows {
			if row.Host == r.URL.Query().Get("host") {
				row.Stale = row.Stale || !row.ExpiresAt.IsZero() && time.Now().After(row.ExpiresAt)
				rows = append(rows, row)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"work": rows})
	case r.Method == http.MethodGet && r.URL.Path == "/v1/resources/state":
		l.looks++
		processes := []map[string]string{}
		for _, command := range l.processes {
			processes = append(processes, map[string]string{"command": command})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"hosts": []any{map[string]any{"id": "box", "telemetry": map[string]any{"processes": processes}}}})
	case r.Method == http.MethodPost:
		var report ledgerRow
		_ = json.NewDecoder(r.Body).Decode(&report)
		if !one && report.Host != "box" {
			http.Error(w, `{"error":{"code":"host_not_found","message":"host not found"}}`, http.StatusNotFound)
			return
		}
		var row *ledgerRow
		for _, known := range l.rows {
			if (one && known.ID == id) || (!one && known.ExternalID == report.ExternalID) {
				row = known
			}
		}
		if row != nil && row.State == "queued" && report.State == "running" && l.onRunning != nil && !l.onRunning(row) {
			http.Error(w, "restarting", http.StatusBadGateway)
			return
		}
		if row == nil {
			row = &report
			row.ID, row.CreatedAt = fmt.Sprintf("w%d", len(l.rows)+1), time.Now()
			row.enter(row.State, row.CreatedAt)
			l.rows = append(l.rows, row)
		}
		if row.State == "queued" || row.State == "running" {
			if report.State != "" {
				row.enter(report.State, time.Now())
			}
			if !one || report.Note != "" {
				row.Note = report.Note
			}
			if !one {
				row.TTLSeconds = report.TTLSeconds
			}
			row.UpdatedAt, row.Stale = time.Now(), false
			row.ExpiresAt = row.UpdatedAt.Add(time.Duration(row.TTLSeconds * float64(time.Second)))
			row.history = append(row.history, row.State+": "+row.Note)
		}
		if l.onHold != nil && row.State == "running" && strings.HasSuffix(row.ExternalID, holdSuffix) {
			l.onHold()
		}
		_ = json.NewEncoder(w).Encode(row)
	}
}

func (l *fakeLedger) change(change func(l *fakeLedger)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	change(l)
}

// book adds a row that no den-tool holds, booked and last renewed some time ago.
func (l *fakeLedger) book(state string, title string, ago time.Duration) *ledgerRow {
	l.mu.Lock()
	defer l.mu.Unlock()
	at := time.Now().Add(-ago)
	row := &ledgerRow{ID: fmt.Sprintf("w%d", len(l.rows)+1), Host: "box", ExternalID: title, Title: title, Owner: "someone", CreatedAt: at, UpdatedAt: at}
	row.enter(state, at)
	l.rows = append(l.rows, row)
	return row
}

func (l *fakeLedger) state(title string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, row := range l.rows {
		if row.Title == title {
			return row.State
		}
	}
	return ""
}

func quickTiming() turnTiming {
	return turnTiming{
		Look: 10 * time.Millisecond, Confirm: 5 * time.Millisecond, Renew: 20 * time.Millisecond,
		PassOver: 150 * time.Millisecond, Silent: 5 * time.Second,
	}
}

// waitingJob is a "resources run --wait" under way.
type waitingJob struct {
	done   chan int
	cancel context.CancelFunc
	stderr *lockedBuffer
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func startWaiting(t *testing.T, client *ResourcesClient, title string, script string) *waitingJob {
	t.Helper()
	return startWaitingWith(t, client, title, script, 180, turnOptions{}, quickTiming())
}

func startWaitingWith(t *testing.T, client *ResourcesClient, title string, script string, ttlSeconds float64, options turnOptions, timing turnTiming) *waitingJob {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	job := &waitingJob{done: make(chan int, 1), cancel: cancel, stderr: &lockedBuffer{}}
	owner := "me"
	if name, _, named := strings.Cut(title, ": "); named {
		owner = name
	}
	report := resourceWorkReport{Host: "box", Title: title, Owner: owner, Resources: []string{}, State: "running", TTLSeconds: ttlSeconds, Source: "command", ExternalID: title, Note: "About a minute."}
	go func() {
		job.done <- runResourcesWaiting(ctx, []string{"sh", "-c", script}, client, report, options, timing, job.stderr)
	}()
	return job
}

func (j *waitingJob) exitCode(t *testing.T) int {
	t.Helper()
	select {
	case code := <-j.done:
		return code
	case <-time.After(time.Minute):
		t.Fatalf("still waiting:\n%s", j.stderr)
		return 0
	}
}

func eventually(t *testing.T, what string, holds func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); !holds(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

func TestResourcesRunWaitKeepsTheOrderBooked(t *testing.T) {
	ledger, client := newFakeLedger(t)
	log := filepath.Join(t.TempDir(), "log")
	other := ledger.book("running", "someone's render", 0)
	jobs := []*waitingJob{}
	for _, title := range []string{"first", "second", "third"} {
		jobs = append(jobs, startWaiting(t, client, title, fmt.Sprintf("echo %s starts >> %s; sleep 0.1; echo %s ends >> %s", title, log, title, log)))
		eventually(t, title+" is booked", func() bool { return ledger.state(title) == "queued" })
	}
	eventually(t, "the third names who is ahead", func() bool {
		return strings.Contains(jobs[2].stderr.String(), "waiting for running: someone's render (someone); queued: first (me); queued: second (me)")
	})
	if _, err := os.Stat(log); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a job started beside a running one: %v", err)
	}
	ledger.change(func(*fakeLedger) { other.enter("completed", time.Now()) })
	for _, job := range jobs {
		if code := job.exitCode(t); code != 0 {
			t.Fatalf("exit code = %d\n%s", code, job.stderr)
		}
	}
	order, err := os.ReadFile(log)
	if want := "first starts\nfirst ends\nsecond starts\nsecond ends\nthird starts\nthird ends\n"; err != nil || string(order) != want {
		t.Fatalf("order = %q, %v", order, err)
	}
	if len(ledger.rows) != 4 {
		t.Fatalf("a job took more than one row: %+v", ledger.rows)
	}
	history := ledger.rows[1].history
	if history[0] != "queued: "+waitingNote+" About a minute." || history[len(history)-1] != "completed: Command exited with status 0. About a minute." {
		t.Fatalf("history = %q", history)
	}
}

func TestResourcesRunWaitPassesOverPlacesNobodyStarts(t *testing.T) {
	ledger, client := newFakeLedger(t)
	expired := ledger.book("queued", "killed, expired", time.Hour)
	ledger.change(func(*fakeLedger) { expired.Stale = true })
	silent := ledger.book("queued", "booked for the day", time.Hour)
	render := ledger.book("running", "render", 0)
	alive := ledger.book("queued", "alive", 0)
	job := startWaiting(t, client, "job", "true")
	eventually(t, "it waits for the live ones", func() bool {
		return strings.Contains(job.stderr.String(), "waiting for running: render (someone); queued: booked for the day (someone); queued: alive (someone)")
	})
	time.Sleep(2 * quickTiming().PassOver)
	if strings.Contains(job.stderr.String(), "passing over") {
		t.Fatalf("a place lost its turn while the machine was busy:\n%s", job.stderr)
	}
	ledger.change(func(*fakeLedger) { render.enter("completed", time.Now()) })
	eventually(t, "the silent place is passed over", func() bool { return strings.Contains(job.stderr.String(), "passing over queued: booked for the day") })
	time.Sleep(2 * quickTiming().PassOver)
	if state := ledger.state("job"); state != "queued" {
		t.Fatalf("job is %s with a live place before it", state)
	}
	// Its holder comes back and takes its turn after all.
	ledger.change(func(*fakeLedger) { silent.UpdatedAt = time.Now(); alive.enter("completed", time.Now()) })
	time.Sleep(2 * quickTiming().PassOver)
	if state := ledger.state("job"); state != "queued" {
		t.Fatalf("job is %s with a renewed place before it", state)
	}
	ledger.change(func(*fakeLedger) { silent.enter("cancelled", time.Now()) })
	if code := job.exitCode(t); code != 0 || strings.Contains(job.stderr.String(), "expired") {
		t.Fatalf("exit code = %d\n%s", code, job.stderr)
	}
}

// Every waiting job judges for itself, but an abandoned place must not keep the
// machine idle once for each of them.
func TestMachineTurnGoesByTheLedgerForAbandonedPlaces(t *testing.T) {
	now := time.Now()
	at := func(ago time.Duration) *time.Time { value := now.Add(-ago); return &value }
	abandoned := turnRow{ID: "a", State: "queued", Title: "abandoned", CreatedAt: *at(time.Hour), UpdatedAt: *at(time.Hour)}
	ended := func(created, started time.Duration) turnRow {
		return turnRow{ID: "b", State: "completed", CreatedAt: *at(created), StartedAt: at(started), UpdatedAt: *at(time.Second), EndedAt: at(time.Second)}
	}
	for name, test := range map[string]struct {
		other turnRow
		waits bool
	}{
		"free for longer than the grace":                     {turnRow{ID: "b", State: "completed", CreatedAt: *at(20 * time.Minute), StartedAt: at(20 * time.Minute), EndedAt: at(3 * time.Minute)}, false},
		"just fallen idle":                                   {ended(2*time.Hour, 2*time.Hour), true},
		"a job behind it waited and has started":             {ended(10*time.Minute, 5*time.Minute), false},
		"a job behind it started without waiting":            {ended(5*time.Minute, 5*time.Minute), true},
		"a job that may go out of turn has started":          {turnRow{ID: "b", ExternalID: outOfTurnPrefix + "b", State: "completed", CreatedAt: *at(10 * time.Minute), StartedAt: at(5 * time.Minute), EndedAt: at(time.Second)}, true},
		"a job before it waited and has started":             {ended(2*time.Hour, 5*time.Minute), true},
		"a job behind it that started before it was renewed": {ended(59*time.Minute, 58*time.Minute), true},
		"a lost job counts until it expired":                 {turnRow{ID: "b", State: "running", Stale: true, CreatedAt: *at(2 * time.Hour), StartedAt: at(2 * time.Hour), ExpiresAt: *at(time.Minute)}, true},
	} {
		place := abandoned
		if strings.Contains(name, "renewed") {
			place.UpdatedAt = *at(3 * time.Minute)
		}
		turn := &machineTurn{timing: defaultTurnTiming(), stderr: io.Discard, announced: map[string]bool{}, place: turnRow{ID: "me", CreatedAt: now}}
		if waits := len(turn.ahead([]turnRow{test.other, place}, now)) > 0; waits != test.waits {
			t.Errorf("%s: waits = %v, want %v", name, waits, test.waits)
		}
	}
}

func TestResourcesRunWaitPassesOnTheExitStatus(t *testing.T) {
	ledger, client := newFakeLedger(t)
	if code := startWaiting(t, client, "job", "exit 7").exitCode(t); code != 7 || ledger.state("job") != "failed" {
		t.Fatalf("exit code = %d, row %s", code, ledger.state("job"))
	}
	var stderr bytes.Buffer
	args := []string{"--wait", "--host", "box", "--purpose", "missing", "--", "no-such-command"}
	if code := runResourcesRun(args, client, &stderr); code != 127 || ledger.state("missing") != "" {
		t.Fatalf("a command that does not exist queued: code %d, row %q", code, ledger.state("missing"))
	}
	if code := runResourcesRun([]string{"--wait", "--host", "elsewhere", "--purpose", "p", "--", "true"}, client, &stderr); code != 1 || !strings.Contains(stderr.String(), "host not found") {
		t.Fatalf("code = %d\n%s", code, &stderr)
	}
}

func TestResourcesRunWaitWaitsForABuildThatIsNotOnTheBoard(t *testing.T) {
	ledger, client := newFakeLedger(t)
	ledger.processes = []string{`"C:\Program Files\MSVC\link.exe" /OUT:x.dll`}
	job := startWaiting(t, client, "job", "true")
	eventually(t, "it waits for the linker", func() bool { return strings.Contains(job.stderr.String(), "not on the board: link") })
	ledger.change(func(l *fakeLedger) { l.processes = []string{"bash -c 'rustc x.rs'", "/usr/bin/hyperlink"} })
	if code := job.exitCode(t); code != 0 {
		t.Fatalf("exit code = %d\n%s", code, job.stderr)
	}
}

func TestResourcesRunWaitOutlastsTheBoard(t *testing.T) {
	ledger, client := newFakeLedger(t)
	ledger.failing = true
	job := startWaiting(t, client, "job", "true")
	eventually(t, "it reports the outage", func() bool { return strings.Contains(job.stderr.String(), "the board, which does not answer") })
	time.Sleep(50 * time.Millisecond)
	if strings.Contains(job.stderr.String(), "our turn") {
		t.Fatalf("started without the board:\n%s", job.stderr)
	}
	ledger.change(func(l *fakeLedger) { l.failing = false })
	if code := job.exitCode(t); code != 0 {
		t.Fatalf("exit code = %d\n%s", code, job.stderr)
	}
}

func TestResourcesRunWaitStopsWhenItsPlaceIsCheckedOut(t *testing.T) {
	ledger, client := newFakeLedger(t)
	ledger.book("running", "render", 0)
	job := startWaiting(t, client, "job", "true")
	eventually(t, "the job is booked", func() bool { return ledger.state("job") == "queued" })
	ledger.change(func(l *fakeLedger) { l.rows[1].enter("cancelled", time.Now()) })
	if code := job.exitCode(t); code != 1 || !strings.Contains(job.stderr.String(), "checked out on the board") {
		t.Fatalf("exit code = %d\n%s", code, job.stderr)
	}
}

// The board's answer decides whether the command starts, up to the last moment.
func TestResourcesRunWaitStartsOnlyWhatTheBoardShowsRunning(t *testing.T) {
	timing := quickTiming()
	timing.Confirm, timing.Renew = 300*time.Millisecond, time.Hour
	started := func(marker string) bool {
		_, err := os.Stat(marker)
		return err == nil
	}
	t.Run("checked out between the two looks", func(t *testing.T) {
		ledger, client := newFakeLedger(t)
		marker := filepath.Join(t.TempDir(), "started")
		job := startWaitingWith(t, client, "job", "touch "+marker, 180, turnOptions{}, timing)
		eventually(t, "the first free look", func() bool {
			ledger.mu.Lock()
			defer ledger.mu.Unlock()
			return ledger.looks == 1
		})
		ledger.change(func(l *fakeLedger) { l.rows[0].enter("cancelled", time.Now()) })
		if code := job.exitCode(t); code != 1 || started(marker) || ledger.state("job") != "cancelled" {
			t.Fatalf("exit code = %d, started %v, row %s\n%s", code, started(marker), ledger.state("job"), job.stderr)
		}
	})
	t.Run("checked out after the second look", func(t *testing.T) {
		ledger, client := newFakeLedger(t)
		ledger.onRunning = func(row *ledgerRow) bool { row.enter("cancelled", time.Now()); return true }
		marker := filepath.Join(t.TempDir(), "started")
		job := startWaiting(t, client, "job", "touch "+marker)
		if code := job.exitCode(t); code != 1 || started(marker) || ledger.state("job") != "cancelled" {
			t.Fatalf("exit code = %d, started %v, row %s\n%s", code, started(marker), ledger.state("job"), job.stderr)
		}
	})
	t.Run("the board fails at the start", func(t *testing.T) {
		ledger, client := newFakeLedger(t)
		marker := filepath.Join(t.TempDir(), "started")
		attempts := 0
		ledger.onRunning = func(*ledgerRow) bool {
			if started(marker) {
				t.Error("started before the board showed it running")
			}
			attempts++
			return attempts == 3
		}
		job := startWaiting(t, client, "job", "touch "+marker)
		if code := job.exitCode(t); code != 0 || !started(marker) || attempts != 3 || ledger.state("job") != "completed" {
			t.Fatalf("exit code = %d, attempts %d, row %s\n%s", code, attempts, ledger.state("job"), job.stderr)
		}
	})
}

// --ttl is the running job's: a short one must not cost the place its turn.
func TestResourcesRunWaitKeepsItsPlaceWithAShortTTL(t *testing.T) {
	ledger, client := newFakeLedger(t)
	log := filepath.Join(t.TempDir(), "log")
	render := ledger.book("running", "render", 0)
	timing := quickTiming()
	timing.Renew = time.Hour
	first := startWaitingWith(t, client, "first", "echo first >> "+log+"; sleep 0.1", 0.01, turnOptions{}, timing)
	eventually(t, "the first is booked", func() bool { return ledger.state("first") == "queued" })
	second := startWaitingWith(t, client, "second", "echo second >> "+log, 180, turnOptions{}, timing)
	eventually(t, "the second is booked", func() bool { return ledger.state("second") == "queued" })
	time.Sleep(100 * time.Millisecond)
	ledger.change(func(*fakeLedger) { render.enter("completed", time.Now()) })
	if first.exitCode(t) != 0 || second.exitCode(t) != 0 {
		t.Fatalf("a job failed:\n%s\n%s", first.stderr, second.stderr)
	}
	if order, err := os.ReadFile(log); err != nil || string(order) != "first\nsecond\n" {
		t.Fatalf("order = %q, %v\n%s", order, err, second.stderr)
	}
}

// A place that expired all the same, such as while its machine slept, is
// renewed before it can take a turn.
func TestResourcesRunWaitRenewsAnExpiredPlace(t *testing.T) {
	ledger, client := newFakeLedger(t)
	render := ledger.book("running", "render", 0)
	timing := quickTiming()
	timing.Renew = time.Hour
	job := startWaitingWith(t, client, "job", "true", 180, turnOptions{}, timing)
	eventually(t, "the job is booked", func() bool { return ledger.state("job") == "queued" })
	ledger.change(func(l *fakeLedger) { l.rows[1].ExpiresAt = time.Now().Add(-time.Second) })
	eventually(t, "the place is renewed", func() bool {
		ledger.mu.Lock()
		defer ledger.mu.Unlock()
		return !ledger.rows[1].Stale && ledger.rows[1].ExpiresAt.After(time.Now())
	})
	ledger.change(func(*fakeLedger) { render.enter("completed", time.Now()) })
	if code := job.exitCode(t); code != 0 {
		t.Fatalf("exit code = %d\n%s", code, job.stderr)
	}
}

// startNext starts a job that takes the next turn and logs its start and end.
func startNext(t *testing.T, client *ResourcesClient, title string, log string) *waitingJob {
	t.Helper()
	script := fmt.Sprintf("echo %s starts >> %s; sleep 0.1; echo %s ends >> %s", title, log, title, log)
	return startWaitingWith(t, client, title, script, 180, turnOptions{Next: true, MaxWait: time.Minute}, quickTiming())
}

func (l *fakeLedger) holds(state string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	count := 0
	for _, row := range l.rows {
		if strings.HasSuffix(row.ExternalID, holdSuffix) && row.State == state {
			count++
		}
	}
	return count
}

func TestResourcesRunNextGoesBeforePlacesBookedEarlier(t *testing.T) {
	ledger, client := newFakeLedger(t)
	log := filepath.Join(t.TempDir(), "log")
	render := ledger.book("running", "render", 0)
	waiting := startWaiting(t, client, "waiting", "echo waiting >> "+log)
	eventually(t, "the other job is booked", func() bool { return ledger.state("waiting") == "queued" })
	next := startNext(t, client, "next", log)
	eventually(t, "it keeps the next turn", func() bool { return ledger.holds("running") == 1 })
	eventually(t, "the other job sees that", func() bool {
		return strings.Contains(waiting.stderr.String(), "running: Keeps the next turn for: next (me)")
	})
	if _, err := os.Stat(log); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a job started beside a running one: %v", err)
	}
	ledger.change(func(*fakeLedger) { render.enter("completed", time.Now()) })
	if next.exitCode(t) != 0 || waiting.exitCode(t) != 0 {
		t.Fatalf("a job failed:\n%s\n%s", next.stderr, waiting.stderr)
	}
	if order, err := os.ReadFile(log); err != nil || string(order) != "next starts\nnext ends\nwaiting\n" {
		t.Fatalf("order = %q, %v", order, err)
	}
	if ledger.holds("running") != 0 || ledger.holds("completed") != 1 {
		t.Fatalf("the hold is still there: %+v", ledger.rows)
	}
}

// logged is a script that logs its start and end.
func logged(name string, log string) string {
	return fmt.Sprintf("echo -n '%s( ' >> %s; sleep 0.1; echo -n '%s) ' >> %s", name, log, name, log)
}

func wantOrder(t *testing.T, log string, want string, jobs ...*waitingJob) {
	t.Helper()
	for _, job := range jobs {
		if code := job.exitCode(t); code != 0 {
			t.Fatalf("exit code = %d\n%s", code, job.stderr)
		}
	}
	if order, err := os.ReadFile(log); err != nil || strings.TrimSpace(string(order)) != want {
		t.Fatalf("order = %q, %v, want %q", order, err, want)
	}
}

// Jobs that take the next turn go one after the other, and one owner's let the
// waiting job of another run between them. Nothing here has a longest wait.
func TestResourcesRunNextTwice(t *testing.T) {
	next := turnOptions{Next: true}
	for name, test := range map[string]struct {
		waiting bool
		second  string
		want    string
	}{
		"nobody else waits":           {false, "ci: a2", "a1( a1) a2( a2)"},
		"another owner waits":         {true, "ci: a2", "a1( a1) b( b) a2( a2)"},
		"two owners take the next":    {false, "cd: a2", "a1( a1) a2( a2)"},
		"two owners, and a third one": {true, "cd: a2", "a1( a1) a2( a2) b( b)"},
	} {
		t.Run(name, func(t *testing.T) {
			ledger, client := newFakeLedger(t)
			log := filepath.Join(t.TempDir(), "log")
			render := ledger.book("running", "render", 0)
			jobs := []*waitingJob{}
			if test.waiting {
				jobs = append(jobs, startWaiting(t, client, "someone: b", logged("b", log)))
				eventually(t, "b is booked", func() bool { return ledger.state("someone: b") == "queued" })
			}
			jobs = append(jobs, startWaitingWith(t, client, "ci: a1", logged("a1", log), 180, next, quickTiming()))
			eventually(t, "a1 keeps the turn", func() bool { return ledger.holds("running") == 1 })
			jobs = append(jobs, startWaitingWith(t, client, test.second, logged("a2", log), 180, next, quickTiming()))
			eventually(t, "a2 does too", func() bool { return ledger.holds("running") == 2 })
			ledger.change(func(*fakeLedger) { render.enter("completed", time.Now()) })
			wantOrder(t, log, test.want, jobs...)
			if ledger.holds("running") != 0 {
				t.Fatal("a hold is still there")
			}
		})
	}
}

// The job that is owed a turn may have been booked behind the one that yields.
// It goes by the order booked, so the place before it has to go.
func TestResourcesRunNextYieldsToALaterPlace(t *testing.T) {
	ledger, client := newFakeLedger(t)
	log := filepath.Join(t.TempDir(), "log")
	ours := ledger.book("running", "build", 0)
	ledger.change(func(*fakeLedger) { ours.Owner = "ci" })
	b := startWaiting(t, client, "someone: b", logged("b", log))
	eventually(t, "b is booked", func() bool { return ledger.state("someone: b") == "queued" })
	next := startWaitingWith(t, client, "ci: a", logged("a", log), 180, turnOptions{Next: true}, quickTiming())
	eventually(t, "a is booked", func() bool { return ledger.state("ci: a") == "queued" })
	c := startWaiting(t, client, "other: c", logged("c", log))
	eventually(t, "c is booked", func() bool { return ledger.state("other: c") == "queued" })
	b.cancel()
	if code := b.exitCode(t); code != 130 {
		t.Fatalf("exit code = %d", code)
	}
	ledger.change(func(*fakeLedger) { ours.enter("completed", time.Now()) })
	wantOrder(t, log, "c( c) a( a)", c, next)
}

func TestMachineTurnOwesOneJobBetweenTwoOfItsOwners(t *testing.T) {
	now := time.Now()
	at := func(ago time.Duration) *time.Time { value := now.Add(-ago); return &value }
	place := func(id string, created, updated time.Duration) turnRow {
		return turnRow{ID: id, Owner: "someone", State: "queued", CreatedAt: *at(created), UpdatedAt: *at(updated)}
	}
	ran := func(owner string, started, ended time.Duration) turnRow {
		return turnRow{ID: "ran-" + owner, Owner: owner, State: "completed", CreatedAt: *at(3 * time.Hour), StartedAt: at(started), EndedAt: at(ended)}
	}
	hold := func(row turnRow) turnRow { row.ExternalID = "x" + holdSuffix; return row }
	ours := ran("ci", 30*time.Minute, 20*time.Minute)
	for name, test := range map[string]struct {
		rows []turnRow
		want string
	}{
		"nothing of ours ran":                       {[]turnRow{place("a", time.Hour, 0)}, ""},
		"ours ran last":                             {[]turnRow{ours, place("b", time.Minute, 0), place("a", time.Hour, 0)}, "a"},
		"ours runs still":                           {[]turnRow{{ID: "r", Owner: "ci", State: "running", StartedAt: at(time.Hour)}, place("a", time.Hour, 0)}, "a"},
		"nobody waits":                              {[]turnRow{ours}, ""},
		"only a job of ours waits":                  {[]turnRow{ours, {ID: "c", Owner: "ci", State: "queued", CreatedAt: now, UpdatedAt: now}}, ""},
		"only a silent place waits":                 {[]turnRow{ours, place("a", time.Hour, 10*time.Minute)}, ""},
		"another one started since":                 {[]turnRow{ours, ran("someone", 10*time.Minute, 5*time.Minute), place("a", time.Hour, 0)}, ""},
		"ours started beside another one":           {[]turnRow{ours, ran("someone", 40*time.Minute, 5*time.Minute), place("a", time.Hour, 0)}, "a"},
		"only a wait of ours was cancelled":         {[]turnRow{hold(ours), place("a", time.Hour, 0)}, ""},
		"another one only kept a turn since we ran": {[]turnRow{ours, hold(ran("someone", 2*time.Minute, time.Minute)), place("a", time.Hour, 0)}, "a"},
	} {
		turn := &machineTurn{timing: defaultTurnTiming(), queued: resourceWorkReport{Owner: "ci"}}
		owed, ok := turn.owedTurn(test.rows, now)
		if !ok {
			owed.ID = ""
		}
		if owed.ID != test.want {
			t.Errorf("%s: owed %q, want %q", name, owed.ID, test.want)
		}
	}
}

func TestResourcesRunNextLetsOneWaitingJobRunBetween(t *testing.T) {
	ledger, client := newFakeLedger(t)
	log := filepath.Join(t.TempDir(), "log")
	ours := ledger.book("running", "the build before", time.Minute)
	ledger.change(func(*fakeLedger) { ours.Owner = "ci" })
	jobs := []*waitingJob{}
	for _, name := range []string{"a", "b"} {
		jobs = append(jobs, startWaiting(t, client, "someone: "+name, logged(name, log)))
		eventually(t, name+" is booked", func() bool { return ledger.state("someone: "+name) == "queued" })
	}
	jobs = append(jobs, startWaitingWith(t, client, "ci: next", logged("next", log), 180, turnOptions{Next: true}, quickTiming()))
	eventually(t, "it lets one go first", func() bool {
		return strings.Contains(jobs[2].stderr.String(), "one waiting job, since the last turn was ours too: queued: someone: a (someone)")
	})
	ledger.change(func(*fakeLedger) { ours.enter("completed", time.Now()) })
	wantOrder(t, log, "a( a) next( next) b( b)", jobs...)
}

func TestResourcesRunMaxWaitStartsAllTheSame(t *testing.T) {
	options := turnOptions{Next: true, MaxWait: 200 * time.Millisecond}
	t.Run("beside a running job", func(t *testing.T) {
		ledger, client := newFakeLedger(t)
		ledger.book("running", "render", 0)
		job := startWaitingWith(t, client, "job", "true", 180, options, quickTiming())
		if code := job.exitCode(t); code != 0 || !strings.Contains(job.stderr.String(), "waited for the longest time allowed") {
			t.Fatalf("exit code = %d\n%s", code, job.stderr)
		}
		if ledger.state("job") != "completed" || ledger.state("render") != "running" || ledger.holds("running") != 0 {
			t.Fatalf("job %s, render %s, %d holds", ledger.state("job"), ledger.state("render"), ledger.holds("running"))
		}
	})
	t.Run("on time, however rarely it looks", func(t *testing.T) {
		for name, slow := range map[string]func(*turnTiming){
			"machine busy": func(timing *turnTiming) { timing.Look = time.Hour },
			"machine free": func(timing *turnTiming) { timing.Confirm, timing.Look = time.Hour, 10*time.Millisecond },
		} {
			ledger, client := newFakeLedger(t)
			if name == "machine busy" {
				ledger.book("running", "render", 0)
			}
			timing := quickTiming()
			slow(&timing)
			began := time.Now()
			job := startWaitingWith(t, client, "job", "true", 180, options, timing)
			if code := job.exitCode(t); code != 0 || time.Since(began) < options.MaxWait || time.Since(began) > options.MaxWait+5*time.Second {
				t.Fatalf("%s: exit code = %d after %s\n%s", name, code, time.Since(began), job.stderr)
			}
		}
	})
	t.Run("without the board, which learns of it later", func(t *testing.T) {
		ledger, client := newFakeLedger(t)
		render := ledger.book("running", "render", 0)
		marker := filepath.Join(t.TempDir(), "started")
		job := startWaitingWith(t, client, "job", "touch "+marker+"; sleep 3", 3, options, quickTiming())
		eventually(t, "the job is booked", func() bool { return ledger.state("job") == "queued" })
		ledger.change(func(l *fakeLedger) { l.failing = true })
		eventually(t, "it starts", func() bool { _, err := os.Stat(marker); return err == nil })
		ledger.change(func(l *fakeLedger) { l.failing = false; render.enter("completed", time.Now()) })
		eventually(t, "the board shows it running", func() bool { return ledger.state("job") == "running" })
		if code := job.exitCode(t); code != 0 || ledger.state("job") != "completed" {
			t.Fatalf("exit code = %d, row %s\n%s", code, ledger.state("job"), job.stderr)
		}
	})
	t.Run("not when its place was checked out", func(t *testing.T) {
		ledger, client := newFakeLedger(t)
		ledger.book("running", "render", 0)
		job := startWaitingWith(t, client, "job", "true", 180, turnOptions{MaxWait: time.Minute}, quickTiming())
		eventually(t, "the job is booked", func() bool { return ledger.state("job") == "queued" })
		ledger.change(func(l *fakeLedger) { l.rows[1].enter("cancelled", time.Now()) })
		if code := job.exitCode(t); code != 1 {
			t.Fatalf("exit code = %d\n%s", code, job.stderr)
		}
	})
}

func TestResourcesRunNextGivesTheTurnBack(t *testing.T) {
	ledger, client := newFakeLedger(t)
	render := ledger.book("running", "render", 0)
	waiting := startWaiting(t, client, "waiting", "true")
	eventually(t, "the other job is booked", func() bool { return ledger.state("waiting") == "queued" })
	// Cancelled while the board still answers, the worst moment.
	kept := make(chan struct{})
	ledger.change(func(l *fakeLedger) {
		l.onHold = func() { l.onHold = nil; close(kept); time.Sleep(50 * time.Millisecond) }
	})
	cancelled := startNext(t, client, "cancelled", os.DevNull)
	<-kept
	cancelled.cancel()
	if code := cancelled.exitCode(t); code != 130 || ledger.holds("running") != 0 || ledger.state("cancelled") != "cancelled" {
		t.Fatalf("exit code = %d, row %s, %d holds", code, ledger.state("cancelled"), ledger.holds("running"))
	}
	ledger.change(func(*fakeLedger) { render.enter("completed", time.Now()) })
	if code := waiting.exitCode(t); code != 0 {
		t.Fatalf("exit code = %d\n%s", code, waiting.stderr)
	}
}

// Someone takes the turn back on the board, and the running job ends at once,
// long before the next renewal: both jobs find the machine free.
func TestResourcesRunNextLosesItsHoldOnTheBoard(t *testing.T) {
	ledger, client := newFakeLedger(t)
	log := filepath.Join(t.TempDir(), "log")
	render := ledger.book("running", "render", 0)
	timing := quickTiming()
	timing.Renew = time.Hour
	first := startWaitingWith(t, client, "someone: first", logged("first", log), 180, turnOptions{}, timing)
	eventually(t, "the first is booked", func() bool { return ledger.state("someone: first") == "queued" })
	next := startWaitingWith(t, client, "ci: next", logged("next", log), 180, turnOptions{Next: true}, timing)
	eventually(t, "the other one keeps the turn", func() bool { return ledger.holds("running") == 1 })
	ledger.change(func(l *fakeLedger) {
		for _, row := range l.rows {
			if strings.HasSuffix(row.ExternalID, holdSuffix) {
				row.enter("cancelled", time.Now())
			}
		}
		render.enter("completed", time.Now())
	})
	wantOrder(t, log, "first( first) next( next)", first, next)
	if !strings.Contains(next.stderr.String(), "taken from us on the board") {
		t.Fatalf("it says nothing about it:\n%s", next.stderr)
	}
}

func TestResourcesRunNextAndMaxWaitNeedWait(t *testing.T) {
	_, client := newFakeLedger(t)
	for _, args := range [][]string{{"--next"}, {"--max-wait", "30m"}, {"--wait", "--max-wait", "30"}, {"--wait", "--max-wait", "0s"}} {
		var stderr bytes.Buffer
		args = append(args, "--host", "box", "--purpose", "p", "--", "true")
		if code := runResourcesRun(args, client, &stderr); code != 2 || !strings.Contains(stderr.String(), "max-wait") {
			t.Errorf("%v: code = %d\n%s", args, code, &stderr)
		}
	}
}

// TestResourcesRunWaitCancels stops den-tool itself, before and after its turn.
func TestResourcesRunWaitCancels(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "den-tool")
	if output, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build den-tool: %v\n%s", err, output)
	}
	ledger, client := newFakeLedger(t)
	render := ledger.book("running", "render", 0)
	start := func(title string) (*exec.Cmd, chan error) {
		command := exec.Command(binary, "resources", "--url", client.baseURL, "run", "--wait", "--host", "box", "--purpose", title, "--", "sh", "-c", "sleep 60 & wait")
		command.Stderr = io.Discard
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = command.Process.Kill() })
		done := make(chan error, 1)
		go func() { done <- command.Wait() }()
		return command, done
	}
	stop := func(title string, command *exec.Cmd, done chan error, want int) {
		if err := command.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(time.Minute):
			t.Fatalf("%s kept going after SIGTERM", title)
		}
		if code := command.ProcessState.ExitCode(); code != want || ledger.state(title) != "cancelled" {
			t.Fatalf("%s: exit code %d, want %d; row %s", title, code, want, ledger.state(title))
		}
	}
	waiting, done := start("waiting")
	eventually(t, "the waiting job is booked", func() bool { return ledger.state("waiting") == "queued" })
	stop("waiting", waiting, done, 130)

	ledger.change(func(*fakeLedger) { render.enter("completed", time.Now()) })
	running, done := start("running")
	eventually(t, "the job runs", func() bool { return ledger.state("running") == "running" })
	time.Sleep(200 * time.Millisecond)
	stop("running", running, done, 128+int(syscall.SIGTERM))
}

func TestProgramName(t *testing.T) {
	for commandLine, want := range map[string]string{
		`"C:\Program Files\MSVC\bin\cl.exe" /c x.cpp`: "cl",
		`C:\Users\agent\.cargo\bin\rustc.exe --crate`: "rustc",
		"/home/agent/.rustup/bin/rustc --edition":     "rustc",
		"bash -c 'rustc x.rs'":                        "bash",
		"":                                            ".",
	} {
		if got := programName(commandLine); got != want {
			t.Errorf("programName(%q) = %q, want %q", commandLine, got, want)
		}
	}
}
