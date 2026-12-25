package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBuildHostRankingSkipsBusySharedMemoryAndStaleHosts(t *testing.T) {
	var state buildResourcesState
	err := json.Unmarshal([]byte(`{
		"hosts": [
			{"id":"disabled","status":"quiet","telemetry":{"cpu_percent":0}},
			{"id":"stale","status":"quiet","stale":true,"telemetry":{"cpu_percent":0}},
			{"id":"gpu-busy","status":"working","telemetry":{"cpu_percent":0,"gpus":[{"utilization_percent":50}]}},
			{"id":"queued","status":"queued","telemetry":{"cpu_percent":0,"gpus":[{"utilization_percent":0}]},
			 "apps":[{"name":"ComfyUI","online":true,"running":0,"queued":1}]},
			{"id":"reported","status":"working","telemetry":{"cpu_percent":0,"gpus":[{"utilization_percent":0}]}},
			{"id":"no-gpu-data","status":"quiet","telemetry":{"cpu_percent":0,"gpus":[{"utilization_percent":null}]}},
			{"id":"building","status":"working","telemetry":{"cpu_percent":0}},
			{"id":"quiet-strix","status":"quiet","telemetry":{"cpu_percent":2,"gpus":[{"utilization_percent":0}]}},
			{"id":"quiet-cpu","status":"quiet","telemetry":{"cpu_percent":8}},
			{"id":"working-cpu","status":"working","telemetry":{"cpu_percent":1}}
		],
		"work": [
			{"host":"reported","state":"running","source":"workbench"},
			{"host":"building","state":"running","source":"build"},
			{"host":"quiet-strix","state":"running","source":"build","stale":true}
		]
	}`), &state)
	if err != nil {
		t.Fatal(err)
	}
	limit := 10.0
	hosts := []buildHost{
		{ID: "disabled"},
		{ID: "stale", Enabled: true},
		{ID: "gpu-busy", Enabled: true, MaxGPUPercent: &limit},
		{ID: "queued", Enabled: true, MaxGPUPercent: &limit},
		{ID: "reported", Enabled: true, MaxGPUPercent: &limit},
		{ID: "no-gpu-data", Enabled: true, MaxGPUPercent: &limit},
		{ID: "building", Enabled: true},
		{ID: "working-cpu", Enabled: true},
		{ID: "quiet-cpu", Enabled: true},
		{ID: "quiet-strix", Enabled: true, MaxGPUPercent: &limit},
	}
	candidates, busy, skipped := rankBuildHosts(hosts, state, "")
	var ids []string
	for _, candidate := range candidates {
		ids = append(ids, candidate.host.ID)
	}
	if want := []string{"quiet-strix", "quiet-cpu", "working-cpu"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("ranked hosts %v, want %v (skipped %v)", ids, want, skipped)
	}
	ids = nil
	for _, host := range busy {
		ids = append(ids, host.ID)
	}
	if want := []string{"gpu-busy", "queued", "reported", "building"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("temporarily busy hosts %v, want %v", ids, want)
	}
}

func TestBuildHostRankingPrefersQuietWorkersToSharing(t *testing.T) {
	var state buildResourcesState
	err := json.Unmarshal([]byte(`{
		"hosts": [
			{"id":"comfy-running","status":"working","telemetry":{"cpu_percent":1},
			 "apps":[{"name":"ComfyUI","online":true,"running":1,"queued":0}]},
			{"id":"comfy-pending","status":"queued","telemetry":{"cpu_percent":2},
			 "apps":[{"name":"ComfyUI","online":true,"running":0,"queued":1}]},
			{"id":"quiet-strix","status":"quiet","telemetry":{"cpu_percent":4}},
			{"id":"quiet-cpu","status":"quiet","telemetry":{"cpu_percent":6}},
			{"id":"building","status":"working","telemetry":{"cpu_percent":1}}
		],
		"work": [
			{"host":"building","state":"running","source":"build"},
			{"host":"comfy-running","state":"running","source":"command"}
		]
	}`), &state)
	if err != nil {
		t.Fatal(err)
	}
	hosts := []buildHost{
		{ID: "comfy-running", Enabled: true, Jobs: 16, JobsWhenBusy: 8},
		{ID: "comfy-pending", Enabled: true, Jobs: 16, JobsWhenBusy: 8},
		{ID: "quiet-strix", Enabled: true, Jobs: 16, JobsWhenBusy: 8},
		{ID: "quiet-cpu", Enabled: true, Jobs: 8},
		{ID: "building", Enabled: true, Jobs: 16, JobsWhenBusy: 8},
	}
	candidates, busy, _ := rankBuildHosts(hosts, state, "")
	var order []string
	var jobs []int
	for _, candidate := range candidates {
		order = append(order, candidate.host.ID)
		jobs = append(jobs, candidate.host.Jobs)
	}
	if want := []string{"quiet-strix", "quiet-cpu", "comfy-pending", "comfy-running"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("ranked hosts %v, want %v", order, want)
	}
	if want := []int{16, 8, 8, 8}; !reflect.DeepEqual(jobs, want) {
		t.Fatalf("jobs in ranked order %v, want %v", jobs, want)
	}
	if len(busy) != 1 || busy[0].ID != "building" {
		t.Fatalf("busy slots = %v, want only the host with a running build", busy)
	}
}

func TestBuildWaitsOnlyForCompatibleWorkers(t *testing.T) {
	for _, name := range []string{"bash", "git", "flock", "df"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("requires Linux build tools: %v", err)
		}
	}
	for _, test := range []struct {
		name       string
		toolchain  string
		wait       bool
		loseLock   bool
		fallback   bool
		cancel     bool
		wantCode   int
		wantStarts int
		wantQueue  bool
	}{
		{name: "wait then run the lane", toolchain: "true", wait: true, wantCode: 75, wantStarts: 1, wantQueue: true},
		{name: "retry after a lock race", toolchain: "true", wait: true, loseLock: true, wantCode: 75, wantStarts: 2, wantQueue: true},
		{name: "try the shared worker after a lock race", toolchain: "true", loseLock: true, fallback: true, wantCode: 75, wantStarts: 2},
		{name: "cancel while waiting", toolchain: "true", wait: true, cancel: true, wantCode: 130, wantQueue: true},
		{name: "worker lacks the toolchain", toolchain: "false", wait: true, wantCode: 1},
		{name: "immediate admission check", toolchain: "true", wait: false, wantCode: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "builds")
			t.Setenv("PATH", base+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("BUILD_TEST_PATH", os.Getenv("PATH"))
			t.Setenv("BUILD_TEST_LOCK", filepath.Join(root, ".lock"))
			t.Setenv("BUILD_TEST_ATTEMPTS", filepath.Join(base, "attempted"))
			t.Setenv("RUSTUP_TOOLCHAIN", "")
			if test.loseLock {
				t.Setenv("BUILD_TEST_RACE", "1")
			} else {
				t.Setenv("BUILD_TEST_RACE", "")
			}
			writeBuildTestFile(t, filepath.Join(base, "ssh"), `#!/usr/bin/env bash
export PATH="$BUILD_TEST_PATH"
remote=${@: -1}
# Occupy the worker only after the first probe has succeeded.
if [[ "$BUILD_TEST_RACE" == 1 && "$remote" == *"'den-build' 'run'"* && ! -e "$BUILD_TEST_ATTEMPTS" ]]; then
    mkdir -p "$(dirname "$BUILD_TEST_LOCK")"
    touch "$BUILD_TEST_ATTEMPTS"
    exec flock "$BUILD_TEST_LOCK" bash -c "$remote"
fi
exec bash -c "$remote"
`, 0o755)
			source := filepath.Join(base, "sample")
			buildTestGit(t, base, "init", "-q", source)
			buildTestGit(t, source, "commit", "-qm", "first", "--allow-empty")
			ref := buildTestGit(t, source, "rev-parse", "HEAD")
			config := buildConfig{
				ProbeTimeoutSeconds: 2,
				QueuePollSeconds:    1,
				Hosts: []buildHost{
					{ID: "worker", Enabled: true, SSH: []string{"worker"}, BuildRoot: root, SourceRoot: base, Jobs: 2},
				},
				Toolchains: map[string]string{"fixture": test.toolchain},
			}
			onlyHost := "worker"
			if test.fallback {
				config.Hosts = append(config.Hosts, buildHost{
					ID: "shared", Enabled: true, SSH: []string{"shared"}, BuildRoot: filepath.Join(base, "shared-builds"),
					SourceRoot: base, Jobs: 16, JobsWhenBusy: 8,
				})
				onlyHost = ""
			}
			job := buildJob{
				repo: "sample", lane: "verify", ref: ref,
				settings: buildLane{
					Command:    []string{"bash", "-c", "echo ran with $CARGO_BUILD_JOBS jobs; exit 75"},
					Toolchains: []string{"fixture"}, MinFreeGiB: 1,
				},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var samples int
			var starts int
			var checkouts []string
			var mu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch r.URL.Path {
				case resourcesPath("state"):
					samples++
					busy := !test.loseLock && (samples == 1 || test.cancel)
					if test.fallback {
						_, _ = io.WriteString(w, `{"hosts":[
							{"id":"worker","status":"quiet"},
							{"id":"shared","status":"working","apps":[{"name":"ComfyUI","running":1,"online":true}]}
						]}`)
					} else if busy {
						_, _ = io.WriteString(w, `{"hosts":[{"id":"worker","status":"working"}],"work":[{"host":"worker","source":"build","state":"running"}]}`)
					} else {
						_, _ = io.WriteString(w, `{"hosts":[{"id":"worker","status":"quiet"}]}`)
					}
				case resourcesPath("work"):
					starts++
					_, _ = io.WriteString(w, `{"id":"run"}`)
				case resourcesPath("work", "run"):
					var update struct{ State string }
					if err := json.NewDecoder(r.Body).Decode(&update); err == nil {
						checkouts = append(checkouts, update.State)
					}
					_, _ = io.WriteString(w, `{}`)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client, err := NewResourcesClient(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			var stdout bytes.Buffer
			stderr := &buildQueueTestOutput{}
			if test.cancel {
				stderr.onQueue = cancel
			}
			code := runBuild(ctx, job, config, onlyHost, test.wait, client, &stdout, stderr)
			if code != test.wantCode || strings.Contains(stderr.String(), "queued sample/verify") != test.wantQueue {
				t.Fatalf("got exit %d, stderr %q", code, stderr.String())
			}
			mu.Lock()
			defer mu.Unlock()
			if starts != test.wantStarts {
				t.Fatalf("worker start attempts = %d, want %d", starts, test.wantStarts)
			}
			wantOutput := "ran with 2 jobs\n"
			if test.fallback {
				wantOutput = "ran with 8 jobs\n"
			}
			if test.wantCode == 75 && stdout.String() != wantOutput {
				t.Fatalf("lane output %q, want %q", stdout.String(), wantOutput)
			}
			if test.loseLock && !reflect.DeepEqual(checkouts, []string{"cancelled", "failed"}) {
				t.Fatalf("checkout states = %v", checkouts)
			}
			if !test.wait && !test.loseLock && samples != 1 {
				t.Fatalf("unexpected retry: read %d host samples", samples)
			}
		})
	}
}

type buildQueueTestOutput struct {
	bytes.Buffer
	onQueue context.CancelFunc
}

func (b *buildQueueTestOutput) Write(data []byte) (int, error) {
	if b.onQueue != nil && bytes.Contains(data, []byte("queued sample/verify")) {
		b.onQueue()
	}
	return b.Buffer.Write(data)
}

func TestBuildRunUsesPinnedCleanCheckoutAndKeepsCache(t *testing.T) {
	for _, name := range []string{"bash", "git", "flock", "df"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("requires Linux build tools: %v", err)
		}
	}
	base := t.TempDir()
	source := filepath.Join(base, "sample")
	root := filepath.Join(base, "worker's builds")
	remoteBin := filepath.Join(base, "bin")
	if err := os.MkdirAll(remoteBin, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", remoteBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BUILD_TEST_PATH", os.Getenv("PATH"))
	t.Setenv("BUILD_TEST_LOCK", filepath.Join(root, ".lock"))
	t.Setenv("BUILD_TEST_UPDATE_LOG", filepath.Join(base, "rustup.log"))
	t.Setenv("RUSTUP_TOOLCHAIN", "1.99.1")
	writeBuildTestFile(t, filepath.Join(remoteBin, "rustup"), `#!/usr/bin/env bash
set -eu
if flock -n "$BUILD_TEST_LOCK" true; then
    echo unlocked >> "$BUILD_TEST_UPDATE_LOG"
fi
printf '%s\n' "$*" >> "$BUILD_TEST_UPDATE_LOG"
case "$*" in
    "update stable --no-self-update") exit 1 ;;
    "run stable rustc --version") echo "rustc fixture" ;;
    "toolchain install --no-self-update") test -z "${RUSTUP_TOOLCHAIN+set}" && grep -q 1.98.7 rust-toolchain.toml ;;
    *) exit 2 ;;
esac
`, 0o755)
	writeBuildTestFile(t, filepath.Join(remoteBin, "rustc"), "#!/usr/bin/env bash\necho rustc of the commit\n", 0o755)
	helperPIDPath := filepath.Join(base, "compiler-helper.pid")
	t.Setenv("BUILD_TEST_HELPER_PID", helperPIDPath)
	t.Cleanup(func() {
		if contents, err := os.ReadFile(helperPIDPath); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(contents))); err == nil {
				if helper, err := os.FindProcess(pid); err == nil {
					_ = helper.Kill()
				}
			}
		}
	})
	writeBuildTestFile(t, filepath.Join(remoteBin, "ssh"), `#!/usr/bin/env bash
export PATH="$BUILD_TEST_PATH"
if [[ ${@: -2:1} == no-tools ]]; then export BUILD_TEST_TOOLCHAIN=no
else export BUILD_TEST_TOOLCHAIN=yes
fi
rustup() { "$BUILD_TEST_RUSTUP" "$@"; }
export -f rustup
exec bash -c "${@: -1}"
`, 0o755)
	t.Setenv("BUILD_TEST_RUSTUP", filepath.Join(remoteBin, "rustup"))
	buildTestGit(t, base, "init", "-q", source)
	writeBuildTestFile(t, filepath.Join(source, "lane"), `#!/usr/bin/env bash
set -eu
test ! -e uncommitted
test ! -e scratch
test "$CARGO_BUILD_JOBS" = 4
test "$BUILD_TEST_ENV" = "has a 'quote'"
if [[ -f target/cache ]]; then
    echo warm
else
    # Simulate a compiler server that outlives the lane.
    sleep 30 </dev/null >/dev/null 2>&1 &
    echo "$!" > "$BUILD_TEST_HELPER_PID"
    echo cold
fi
mkdir -p target
touch target/cache scratch
cat version
if [[ -e rust-toolchain.toml ]]; then echo "toolchain variable: ${RUSTUP_TOOLCHAIN:-none}"; fi
exit "$(cat status)"
`, 0o755)
	writeBuildTestFile(t, filepath.Join(source, "version"), "original\n", 0o644)
	writeBuildTestFile(t, filepath.Join(source, "status"), "0\n", 0o644)
	buildTestGit(t, source, "add", ".")
	buildTestGit(t, source, "commit", "-qm", "first")
	first := buildTestGit(t, source, "rev-parse", "HEAD")
	writeBuildTestFile(t, filepath.Join(source, "version"), "next\n", 0o644)
	writeBuildTestFile(t, filepath.Join(source, "status"), "37\n", 0o644)
	buildTestGit(t, source, "commit", "-qam", "second")
	second := buildTestGit(t, source, "rev-parse", "HEAD")
	writeBuildTestFile(t, filepath.Join(source, "rust-toolchain.toml"), "[toolchain]\nchannel = \"1.98.7\"\n", 0o644)
	buildTestGit(t, source, "add", ".")
	buildTestGit(t, source, "commit", "-qm", "pinned")
	pinned := buildTestGit(t, source, "rev-parse", "HEAD")
	writeBuildTestFile(t, filepath.Join(source, "version"), "dirty source\n", 0o644)
	buildTestGit(t, source, "add", "version")
	writeBuildTestFile(t, filepath.Join(source, "uncommitted"), "local changes\n", 0o644)

	var mu sync.Mutex
	var work []resourceWorkReport
	var finished []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case resourcesPath("state"):
			_, _ = io.WriteString(w, `{"hosts":[
				{"id":"no-tools","status":"quiet","telemetry":{"cpu_percent":1}},
				{"id":"worker","status":"quiet","telemetry":{"cpu_percent":5}}
			]}`)
		case resourcesPath("work"):
			var report resourceWorkReport
			if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
				t.Error(err)
			}
			work = append(work, report)
			_, _ = io.WriteString(w, `{"id":"test-work"}`)
		case resourcesPath("work", "test-work"):
			var update struct{ State string }
			if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
				t.Error(err)
			}
			finished = append(finished, update.State)
			_, _ = io.WriteString(w, `{"id":"test-work"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	config := buildConfig{
		ProbeTimeoutSeconds: 5,
		Hosts: []buildHost{
			{ID: "no-tools", Enabled: true, SSH: []string{"no-tools"}, BuildRoot: root, SourceRoot: base, Jobs: 4},
			{ID: "worker", Enabled: true, SSH: []string{"worker"}, BuildRoot: root, SourceRoot: base, Jobs: 4},
		},
		Toolchains: map[string]string{"fixture": `test "$BUILD_TEST_TOOLCHAIN" = yes`},
		Repositories: map[string]buildRepository{
			"sample": {Keep: []string{"target"}, Lanes: map[string]buildLane{
				"verify": {
					Command: []string{"./lane"}, Toolchains: []string{"fixture"}, MinFreeGiB: 1,
					Env: map[string]string{"BUILD_TEST_ENV": "has a 'quote'"},
				},
				"verify-stable": {
					Command: []string{"./lane"}, Toolchains: []string{"fixture"}, MinFreeGiB: 1,
					Env: map[string]string{"BUILD_TEST_ENV": "has a 'quote'", "RUSTUP_TOOLCHAIN": "stable"},
				},
			}},
		},
	}
	body, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(base, "config.json")
	writeBuildTestFile(t, configPath, string(body), 0o644)

	for _, run := range []struct {
		ref, lane, output string
		status            int
	}{
		{ref: first, lane: "gpu", status: 2},
		{ref: first, lane: "verify", output: "cold\noriginal\n", status: 0},
		{ref: second, lane: "verify-stable", output: "warm\nnext\n", status: 37},
		{ref: pinned, lane: "verify-stable", output: "warm\nnext\ntoolchain variable: none\n", status: 37},
	} {
		var stdout, stderr bytes.Buffer
		args := []string{"build", "run", "--config", configPath, "--url", server.URL, "--repo", "sample", "--lane", run.lane, "--ref", run.ref}
		if code := runCLI(args, &stdout, &stderr); code != run.status || stdout.String() != run.output {
			t.Fatalf("build %s %s: got %d %q, want %d %q. stderr: %s", run.lane, run.ref, code, stdout.String(), run.status, run.output, stderr.String())
		}
		if run.ref == pinned && !strings.Contains(stderr.String(), "rustc of the commit") {
			t.Fatalf("build did not report the commit's compiler: %s", stderr.String())
		}
		if run.ref == second && (!strings.Contains(stderr.String(), "warning: could not check for a Rust stable update") ||
			!strings.Contains(stderr.String(), "rustc fixture")) {
			t.Fatalf("build did not report the failed update and installed compiler: %s", stderr.String())
		}
	}

	updateLog, err := os.ReadFile(filepath.Join(base, "rustup.log"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "update stable --no-self-update\nrun stable rustc --version\ntoolchain install --no-self-update\n"; string(updateLog) != want {
		t.Fatalf("rustup calls = %q, want %q only for the stable lane while the worker is locked", updateLog, want)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(work) != 3 || !reflect.DeepEqual(finished, []string{"completed", "failed", "failed"}) {
		t.Fatalf("work ledger got %v, checkout states %v", work, finished)
	}
	for index, ref := range []string{first, second, pinned} {
		report := work[index]
		if report.Host != "worker" || report.Source != buildWorkSource || report.State != "running" ||
			!strings.Contains(report.Note, ref) || report.ExternalID == "" {
			t.Errorf("wrong build report: %+v", report)
		}
	}
	if work[0].ExternalID == work[1].ExternalID {
		t.Fatal("separate runs must have separate ledger rows")
	}
}

// A worker with push_from has no access to this machine, and one with
// min_free_gib drops its checkouts instead of refusing lanes when space is low.
// Any worker drops kept caches that outgrow keep_max_gib.
func TestBuildPushesCommitAndClearsSmallWorker(t *testing.T) {
	for _, name := range []string{"bash", "git", "flock"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("requires Linux build tools: %v", err)
		}
	}
	base := t.TempDir()
	bin := filepath.Join(base, "bin")
	root := filepath.Join(base, "work")
	unmanaged := filepath.Join(root, "mine", "checkout", "keep-me")
	for _, directory := range []string{bin, filepath.Dir(unmanaged)} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeBuildTestFile(t, unmanaged, "", 0o644)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("RUSTUP_TOOLCHAIN", "")
	writeBuildTestFile(t, filepath.Join(bin, "ssh"), "#!/usr/bin/env bash\nexec bash -c \"${@: -1}\"\n", 0o755)
	freeGiB := filepath.Join(base, "free-gib")
	t.Setenv("BUILD_TEST_FREE_GIB", freeGiB)
	t.Setenv("BUILD_TEST_CACHE", filepath.Join(root, "sample", "checkout", "target"))
	// The fixture's free space comes back when the cache is gone.
	writeBuildTestFile(t, filepath.Join(bin, "df"), `#!/usr/bin/env bash
free=100
if [[ -e "$BUILD_TEST_CACHE" ]]; then free=$(cat "$BUILD_TEST_FREE_GIB"); fi
printf 'Avail\n%s\n' $((free * 1024 * 1024 * 1024))
`, 0o755)
	keptKiB := filepath.Join(base, "kept-kib")
	t.Setenv("BUILD_TEST_KEPT_KIB", keptKiB)
	writeBuildTestFile(t, filepath.Join(bin, "du"), `#!/usr/bin/env bash
if [[ ! -e "$BUILD_TEST_CACHE" ]]; then printf '0\ttotal\n'; exit 1; fi
kib=$(cat "$BUILD_TEST_KEPT_KIB")
printf '%s\ttarget\n%s\ttotal\n' "$kib" "$kib"
`, 0o755)

	projects := filepath.Join(base, "it's dev")
	source := filepath.Join(projects, "sample")
	if err := os.MkdirAll(projects, 0o755); err != nil {
		t.Fatal(err)
	}
	buildTestGit(t, base, "init", "-q", source)
	buildTestGit(t, source, "commit", "-qm", "first", "--allow-empty")
	job := buildJob{
		repo: "sample", lane: "verify", ref: buildTestGit(t, source, "rev-parse", "HEAD"),
		repository: buildRepository{Keep: []string{"target"}, KeepMaxGiB: 2},
		settings: buildLane{
			Command:    []string{"bash", "-c", "if [[ -d target ]]; then echo warm; else echo cold; fi; mkdir -p target; touch target/cache"},
			MinFreeGiB: 64,
		},
	}
	config := buildConfig{ProbeTimeoutSeconds: 10, Toolchains: map[string]string{"missing": "false"}, Hosts: []buildHost{{
		ID: "worker", Enabled: true, SSH: []string{"-F", "some config", "worker"}, Jobs: 2, MinFreeGiB: 20,
		PushFrom: projects, SourceRoot: filepath.Join(base, "source"), BuildRoot: root,
	}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == resourcesPath("state") {
			_, _ = io.WriteString(w, `{"hosts":[{"id":"worker","status":"quiet"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"run"}`)
	}))
	defer server.Close()
	client, err := NewResourcesClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	// A worker that names its lanes gets nothing of any other repository.
	elsewhere := config
	elsewhere.Hosts = slices.Clone(config.Hosts)
	elsewhere.Hosts[0].Lanes = []string{"public/verify"}
	for _, onlyHost := range []string{"", "worker"} {
		var stderr bytes.Buffer
		if code := runBuild(t.Context(), job, elsewhere, onlyHost, true, client, io.Discard, &stderr); code == 0 ||
			!strings.Contains(stderr.String(), "worker: takes only public/verify") {
			t.Fatalf("lane outside the worker's lanes: exit %d, stderr %s", code, stderr.String())
		}
	}
	for _, directory := range []string{config.Hosts[0].SourceRoot, filepath.Join(root, "sample")} {
		if _, err := os.Stat(directory); !os.IsNotExist(err) {
			t.Fatalf("a lane the worker does not take left %s on it: %v", directory, err)
		}
	}
	config.Hosts[0].Lanes = []string{"sample/verify"}

	refused := job
	refused.settings.Toolchains = []string{"missing"}
	var refusal bytes.Buffer
	if code := runBuild(t.Context(), refused, config, "", false, client, io.Discard, &refusal); code == 0 ||
		!strings.Contains(refusal.String(), "toolchain missing is unavailable") {
		t.Fatalf("missing toolchain: exit %d, stderr %s", code, refusal.String())
	}
	if _, err := os.Stat(config.Hosts[0].SourceRoot); !os.IsNotExist(err) {
		t.Fatalf("a refused lane pushed its repository to the worker: %v", err)
	}

	hook := filepath.Join(source, ".git", "hooks", "pre-push")
	writeBuildTestFile(t, hook, "#!/usr/bin/env bash\necho 'not public' >&2\nexit 1\n", 0o755)
	refusal.Reset()
	if code := runBuild(t.Context(), job, config, "", false, client, io.Discard, &refusal); code == 0 || !strings.Contains(refusal.String(), "not public") {
		t.Fatalf("commit refused by the pre-push hook: exit %d, stderr %s", code, refusal.String())
	}
	if refs := buildTestGit(t, filepath.Join(config.Hosts[0].SourceRoot, "sample"), "for-each-ref"); refs != "" {
		t.Fatalf("a refused commit reached the worker: %s", refs)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}

	for _, run := range []struct{ free, kept, output string }{
		{free: "100", kept: "0", output: "cold\n"},
		{free: "20", kept: "2097152", output: "warm\n"},
		{free: "19", kept: "2097152", output: "cold\n"},
		{free: "20", kept: "2097153", output: "cold\n"},
	} {
		writeBuildTestFile(t, freeGiB, run.free, 0o644)
		writeBuildTestFile(t, keptKiB, run.kept, 0o644)
		var stdout, stderr bytes.Buffer
		if code := runBuild(t.Context(), job, config, "", false, client, &stdout, &stderr); code != 0 || stdout.String() != run.output {
			t.Fatalf("with %s GiB free and %s KiB kept: exit %d, output %q, want %q. stderr: %s", run.free, run.kept, code, stdout.String(), run.output, stderr.String())
		}
	}
	if _, err := os.Stat(unmanaged); err != nil {
		t.Fatalf("clearing touched a checkout that den-build does not manage: %v", err)
	}

	job.ref = strings.Repeat("1", 40)
	var stdout, stderr bytes.Buffer
	if code := runBuild(t.Context(), job, config, "", false, client, &stdout, &stderr); code == 0 ||
		!strings.Contains(stderr.String(), "push commit "+job.ref) {
		t.Fatalf("unknown commit: exit %d, stderr %s", code, stderr.String())
	}
}

func buildTestGit(t *testing.T, directory string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", directory, "-c", "user.name=Build test", "-c", "user.email=build@test.invalid"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeBuildTestFile(t *testing.T, path string, contents string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
}

func TestBuildConfigRefusesUnknownHostLanes(t *testing.T) {
	config := buildConfig{
		ProbeTimeoutSeconds: 1,
		Repositories:        map[string]buildRepository{"sample": {Lanes: map[string]buildLane{"verify": {Command: []string{"true"}, MinFreeGiB: 1}}}},
	}
	for lane, valid := range map[string]bool{"sample/verify": true, "sample/other": false, "sample": false, "other/verify": false} {
		config.Hosts = []buildHost{{ID: "worker", SSH: []string{"worker"}, SourceRoot: "/source", BuildRoot: "/work", Jobs: 1, Lanes: []string{lane}}}
		if err := config.validate(); (err == nil) != valid {
			t.Errorf("lane %q: %v", lane, err)
		}
	}
	config.Hosts[0].Lanes = []string{}
	if config.validate() == nil {
		t.Error("an empty list of lanes must not mean every lane")
	}
}
