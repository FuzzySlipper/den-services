package review

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	laterVerifyPath  = ".github/workflows/verify.yml"
	laterPairPath    = ".github/workflows/pair.yml"
	laterDocsPath    = ".github/workflows/docs.yml"
	laterShadersPath = ".github/workflows/shaders.yml"
)

// laterWorkflowRun is one workflow run and the check runs it produced. Position
// 0 is the gated commit and position n the nth commit after it.
type laterWorkflowRun struct {
	position   int
	path       string
	status     string
	conclusion string
	checks     map[string]string
}

// laterFixture is a ref with later commits after the gated one, served the way
// GitHub serves it: runs newest first, compare pages oldest first, at most 100
// entries a page, and check runs joined to workflow runs by check suite.
type laterFixture struct {
	later        int
	runs         []laterWorkflowRun
	read         []int
	comparePages []string
	requests     int
}

func (f *laterFixture) add(position int, path string, conclusion string, checks map[string]string) {
	status := "completed"
	if conclusion == "" {
		status = "in_progress"
	}
	f.runs = append(f.runs, laterWorkflowRun{position: position, path: path, status: status, conclusion: conclusion, checks: checks})
}

func laterFixtureSHA(position int) string {
	return fmt.Sprintf("%040x", position+1)
}

func (f *laterFixture) serve(t *testing.T) *httptest.Server {
	t.Helper()
	type workflowRun struct {
		ID           int64  `json:"id"`
		HeadSHA      string `json:"head_sha"`
		Path         string `json:"path"`
		Event        string `json:"event"`
		Status       string `json:"status"`
		Conclusion   string `json:"conclusion"`
		CheckSuiteID int64  `json:"check_suite_id"`
	}
	var workflowRuns []workflowRun
	checkRuns := map[string][]map[string]any{}
	for index, run := range f.runs {
		id := int64(run.position*1000 + index + 1)
		sha := laterFixtureSHA(run.position)
		workflowRuns = append(workflowRuns, workflowRun{
			ID: id, HeadSHA: sha, Path: run.path, Event: "push", Status: run.status, Conclusion: run.conclusion, CheckSuiteID: id + 500_000,
		})
		for name, conclusion := range run.checks {
			status := "completed"
			if conclusion == "" {
				status = "in_progress"
			}
			checkRuns[sha] = append(checkRuns[sha], map[string]any{
				"id": id, "name": name, "status": status, "conclusion": conclusion, "check_suite": map[string]any{"id": id + 500_000},
			})
		}
	}
	slices.SortFunc(workflowRuns, func(a workflowRun, b workflowRun) int { return int(b.ID - a.ID) })
	write := func(w http.ResponseWriter, payload any) {
		if err := json.NewEncoder(w).Encode(payload); err != nil {
			t.Errorf("encoding response: %v", err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests++
		page := 1
		if raw := r.URL.Query().Get("page"); raw != "" {
			page, _ = strconv.Atoi(raw)
		}
		switch {
		case r.URL.Path == "/repos/owner/repo/compare/"+laterFixtureSHA(0)+"...main":
			f.comparePages = append(f.comparePages, strconv.Itoa(page))
			commits := []map[string]string{}
			for position := (page-1)*100 + 1; position <= min(page*100, f.later); position++ {
				commits = append(commits, map[string]string{"sha": laterFixtureSHA(position)})
			}
			write(w, map[string]any{"status": "ahead", "total_commits": f.later, "commits": commits})
		case r.URL.Path == "/repos/owner/repo/actions/runs":
			matching := workflowRuns
			if sha := r.URL.Query().Get("head_sha"); sha != "" {
				matching = slices.DeleteFunc(slices.Clone(workflowRuns), func(run workflowRun) bool { return run.HeadSHA != sha })
			}
			start := min((page-1)*100, len(matching))
			write(w, map[string]any{"workflow_runs": matching[start:min(start+100, len(matching))]})
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			sha := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/owner/repo/commits/"), "/check-runs")
			position, err := strconv.ParseInt(sha, 16, 64)
			if err != nil {
				t.Errorf("check runs read for %q", sha)
			}
			if position > 1 {
				f.read = append(f.read, int(position-1))
			}
			write(w, map[string]any{"check_runs": checkRuns[sha]})
		default:
			t.Errorf("unexpected request %s", r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func (f *laterFixture) check(t *testing.T, required ...string) GitHubCheckResult {
	t.Helper()
	server := f.serve(t)
	result, err := NewGitHubClient(server.URL, "", time.Second).CheckChange(context.Background(), GitHubChangeQuery{
		Repository: "owner/repo", CommitSHA: laterFixtureSHA(0), Ref: "main",
		RequiredChecks: required, LaterCommitLimit: 5,
	})
	if err != nil {
		t.Fatalf("CheckChange() error = %v", err)
	}
	return result
}

// satisfiedAt returns the position of the commit whose run decided name.
func satisfiedAt(t *testing.T, result GitHubCheckResult, name string) int {
	t.Helper()
	for _, run := range result.CheckRuns {
		if run.Name == name {
			position, err := strconv.ParseInt(run.HeadSHA, 16, 64)
			if err != nil {
				t.Fatalf("%s has head %q", name, run.HeadSHA)
			}
			return int(position - 1)
		}
	}
	t.Fatalf("no %s in %+v", name, result.CheckRuns)
	return 0
}

// newCommonAndRareFixture is rusty-engine on 2026-12-23: the gated commit
// failed verify and its pair run was cancelled while it waited. verify passes on
// most later commits, pair only at position 70.
func newCommonAndRareFixture() *laterFixture {
	fixture := &laterFixture{later: 80}
	fixture.add(0, laterVerifyPath, "failure", map[string]string{"verify-rust": "failure"})
	fixture.add(0, laterPairPath, "cancelled", nil)
	for position := 1; position <= fixture.later; position++ {
		if position >= 7 {
			fixture.add(position, laterVerifyPath, "success", map[string]string{"verify-rust": "success"})
		}
		if position == 70 {
			fixture.add(position, laterPairPath, "success", map[string]string{"pair-linux": "success", "pair": "success"})
		} else {
			fixture.add(position, laterPairPath, "cancelled", nil)
		}
	}
	return fixture
}

func TestCheckChangeFindsRarePassWhenACommonCheckIsAlsoMissing(t *testing.T) {
	fixture := newCommonAndRareFixture()
	result := fixture.check(t, "pair", "verify-rust")
	if result.Status != GitHubCheckGateStatusPassed {
		t.Fatalf("read commits %v, result = %+v", fixture.read, result)
	}
	if verify, pair := satisfiedAt(t, result, "verify-rust"), satisfiedAt(t, result, "pair"); verify != 7 || pair != 70 {
		t.Fatalf("verify-rust from commit %d and pair from commit %d, want 7 and 70", verify, pair)
	}
}

func TestCheckChangeFindsRarePassWhenTheGatedCommitRanNeitherWorkflow(t *testing.T) {
	fixture := &laterFixture{later: 70}
	fixture.add(0, laterVerifyPath, "failure", map[string]string{"verify-rust": "failure"})
	for position := 1; position <= fixture.later; position++ {
		if position >= 3 {
			fixture.add(position, laterVerifyPath, "success", map[string]string{"verify-rust": "success"})
			fixture.add(position, laterDocsPath, "success", map[string]string{"verify-docs": "success"})
		}
	}
	fixture.add(62, laterPairPath, "success", map[string]string{"pair": "success"})
	result := fixture.check(t, "pair", "verify-rust", "verify-docs")
	if result.Status != GitHubCheckGateStatusPassed {
		t.Fatalf("read commits %v, result = %+v", fixture.read, result)
	}
	if docs, pair := satisfiedAt(t, result, "verify-docs"), satisfiedAt(t, result, "pair"); docs != 3 || pair != 62 {
		t.Fatalf("verify-docs from commit %d and pair from commit %d, want 3 and 62", docs, pair)
	}
}

func TestCheckChangeUnneededWorkflowTakesUpNoPlace(t *testing.T) {
	// Seven workflows the gate does not need pass on every commit before the
	// one that has pair, and none of them ran on the gated commit.
	fixture := &laterFixture{later: 40}
	fixture.add(0, laterPairPath, "cancelled", nil)
	for position := 1; position <= 30; position++ {
		fixture.add(position, laterShadersPath, "success", map[string]string{"shader-matrix": "success"})
	}
	for extra := 1; extra <= 6; extra++ {
		name := fmt.Sprintf("extra-%d", extra)
		for position := extra * 2; position <= 30; position++ {
			fixture.add(position, ".github/workflows/"+name+".yml", "success", map[string]string{name: "success"})
		}
	}
	fixture.add(35, laterPairPath, "success", map[string]string{"pair": "success"})
	result := fixture.check(t, "pair")
	if result.Status != GitHubCheckGateStatusPassed || satisfiedAt(t, result, "pair") != 35 {
		t.Fatalf("read commits %v, result = %+v", fixture.read, result)
	}
	if len(fixture.read) > 8 {
		t.Fatalf("read commits %v, want at most one for each workflow", fixture.read)
	}
}

func TestCheckChangeReadsPastTheFirstHundredLaterCommits(t *testing.T) {
	fixture := newCommonAndRareFixture()
	fixture.runs = slices.DeleteFunc(fixture.runs, func(run laterWorkflowRun) bool { return run.position == 70 })
	fixture.later = 250
	fixture.add(180, laterPairPath, "success", map[string]string{"pair": "success"})
	result := fixture.check(t, "pair", "verify-rust")
	if result.Status != GitHubCheckGateStatusPassed || satisfiedAt(t, result, "pair") != 180 {
		t.Fatalf("read commits %v, result = %+v", fixture.read, result)
	}
	if got := strings.Join(fixture.comparePages, ","); got != "1,2,3" {
		t.Fatalf("compare pages = %s", got)
	}
}

func TestCheckChangeReadsTheRealHeadOfALongRef(t *testing.T) {
	// The check comes from no workflow Actions lists, so only the head has it.
	fixture := &laterFixture{later: 130}
	fixture.add(0, laterVerifyPath, "success", map[string]string{"verify-rust": "success"})
	fixture.add(130, "", "success", map[string]string{"external": "success"})
	result := fixture.check(t, "external", "verify-rust")
	if result.Status != GitHubCheckGateStatusPassed || satisfiedAt(t, result, "external") != 130 {
		t.Fatalf("read commits %v, result = %+v", fixture.read, result)
	}
}

func TestCheckChangeSaysWhenTheSearchWasCutOff(t *testing.T) {
	t.Run("more later commits than the page limit", func(t *testing.T) {
		fixture := &laterFixture{later: 730}
		fixture.add(0, laterVerifyPath, "success", map[string]string{"verify-rust": "success"})
		fixture.add(725, laterPairPath, "", nil)
		result := fixture.check(t, "pair", "verify-rust")
		if result.Status != GitHubCheckGateStatusPending || !strings.Contains(result.Summary, "cut off: 300 of 730 later commits were not listed") {
			t.Fatalf("result = %+v", result)
		}
		if got := strings.Join(fixture.comparePages, ","); got != "1,5,6,7,8" {
			t.Fatalf("compare pages = %s, want the first and the newest", got)
		}
		if !slices.Contains(fixture.read, 730) {
			t.Fatalf("read commits %v, want the ref head", fixture.read)
		}
	})

	t.Run("more workflow runs than the page limit", func(t *testing.T) {
		fixture := &laterFixture{later: 300}
		fixture.add(0, laterVerifyPath, "failure", map[string]string{"verify-rust": "failure"})
		for position := 1; position <= fixture.later; position++ {
			fixture.add(position, laterVerifyPath, "cancelled", nil)
			fixture.add(position, laterPairPath, "cancelled", nil)
		}
		result := fixture.check(t, "verify-rust")
		if result.Status != GitHubCheckGateStatusFailed || !strings.Contains(result.FailureSummary, "cut off: only the newest 500 workflow runs were listed") {
			t.Fatalf("result = %+v", result)
		}
	})

	t.Run("a pass needs no explanation", func(t *testing.T) {
		fixture := &laterFixture{later: 730}
		fixture.add(0, laterPairPath, "cancelled", nil)
		fixture.add(725, laterPairPath, "success", map[string]string{"pair": "success"})
		result := fixture.check(t, "pair")
		if result.Status != GitHubCheckGateStatusPassed || result.SearchCutOff != "" || strings.Contains(result.Summary, "cut off") {
			t.Fatalf("result = %+v", result)
		}
	})

	t.Run("a complete search is not cut off", func(t *testing.T) {
		fixture := newCommonAndRareFixture()
		result := fixture.check(t, "pair", "never-runs")
		if result.Status != GitHubCheckGateStatusPending || result.SearchCutOff != "" {
			t.Fatalf("result = %+v", result)
		}
	})
}

func TestCheckChangeBoundsTheRequestsOfOnePass(t *testing.T) {
	t.Run("while the checks are still running", func(t *testing.T) {
		fixture := &laterFixture{later: 90}
		fixture.add(0, laterVerifyPath, "failure", map[string]string{"verify-rust": "failure"})
		fixture.add(0, laterPairPath, "cancelled", nil)
		for position := 1; position <= fixture.later; position++ {
			fixture.add(position, laterVerifyPath, "", map[string]string{"verify-rust": ""})
			fixture.add(position, laterDocsPath, "success", map[string]string{"verify-docs": "success"})
		}
		fixture.add(40, laterPairPath, "", nil)
		result := fixture.check(t, "pair", "verify-rust")
		if result.Status != GitHubCheckGateStatusPending || result.AllObservedChecksTerminal {
			t.Fatalf("result = %+v", result)
		}
		if len(fixture.read) > 10 {
			t.Fatalf("read commits %v, want at most the limit for each missing check", fixture.read)
		}
	})

	t.Run("with more workflows than the read limit", func(t *testing.T) {
		fixture := &laterFixture{later: 60}
		fixture.add(0, laterPairPath, "cancelled", nil)
		for position := 1; position <= 50; position++ {
			name := fmt.Sprintf("extra-%d", position)
			fixture.add(position, ".github/workflows/"+name+".yml", "success", map[string]string{name: "success"})
		}
		result := fixture.check(t, "pair")
		if result.Status != GitHubCheckGateStatusPending || !strings.Contains(result.Summary, "checks were read on only 20 later commits") {
			t.Fatalf("result = %+v", result)
		}
		if len(fixture.read) != maxLaterCommitReads || fixture.read[maxLaterCommitReads-1] != fixture.later {
			t.Fatalf("read commits %v, want %d ending with the ref head", fixture.read, maxLaterCommitReads)
		}
	})
}

func TestCheckChangeReadsALaterRunBehindRunsOfAnotherWorkflow(t *testing.T) {
	// Both checks failed on the gated commit. Only seeing pair's later run keeps
	// the gate from failing early.
	fixture := &laterFixture{later: 20}
	fixture.add(0, laterVerifyPath, "failure", map[string]string{"verify-rust": "failure"})
	fixture.add(0, laterPairPath, "failure", map[string]string{"pair": "failure"})
	for position := 1; position <= 8; position++ {
		fixture.add(position, laterVerifyPath, "", map[string]string{"verify-rust": ""})
	}
	fixture.add(12, laterPairPath, "", map[string]string{"pair": ""})
	result := fixture.check(t, "pair", "verify-rust")
	if result.Status != GitHubCheckGateStatusPending || satisfiedAt(t, result, "pair") != 12 {
		t.Fatalf("read commits %v, result = %+v", fixture.read, result)
	}
}

func TestCheckChangeKeepsALaterFailurePending(t *testing.T) {
	fixture := &laterFixture{later: 3}
	fixture.add(0, laterVerifyPath, "failure", map[string]string{"verify-rust": "failure"})
	fixture.add(0, laterPairPath, "cancelled", nil)
	fixture.add(2, laterVerifyPath, "success", map[string]string{"verify-rust": "success"})
	fixture.add(3, laterPairPath, "failure", map[string]string{"pair": "failure"})
	result := fixture.check(t, "pair", "verify-rust")
	if result.Status != GitHubCheckGateStatusPending || len(result.MissingRequiredChecks) != 0 || satisfiedAt(t, result, "pair") != 3 {
		t.Fatalf("result = %+v", result)
	}
}

func TestCheckChangeFindsAJobOnlySomeRunsHave(t *testing.T) {
	fixture := &laterFixture{later: 9}
	fixture.add(0, laterVerifyPath, "success", map[string]string{"verify-rust": "success"})
	for position := 1; position <= fixture.later; position++ {
		checks := map[string]string{"verify-rust": "success"}
		if position == 3 {
			checks["conditional"] = "success"
		}
		fixture.add(position, laterVerifyPath, "success", checks)
	}
	result := fixture.check(t, "conditional", "verify-rust")
	if result.Status != GitHubCheckGateStatusPassed || satisfiedAt(t, result, "conditional") != 3 {
		t.Fatalf("read commits %v, result = %+v", fixture.read, result)
	}
}

func TestCheckChangeFindsAJobOnlySomeRunsHaveWhileAnotherWorkflowRuns(t *testing.T) {
	// A serialized workflow such as pair always has a run in progress somewhere.
	fixture := &laterFixture{later: 9}
	fixture.add(0, laterVerifyPath, "success", map[string]string{"verify-rust": "success"})
	fixture.add(1, laterVerifyPath, "success", map[string]string{"verify-rust": "success"})
	fixture.add(2, laterDocsPath, "success", map[string]string{"verify-docs": "success"})
	fixture.add(3, laterVerifyPath, "success", map[string]string{"verify-rust": "success", "conditional": "success"})
	fixture.add(8, laterPairPath, "", map[string]string{"pair-linux": ""})
	result := fixture.check(t, "conditional", "verify-rust")
	if result.Status != GitHubCheckGateStatusPassed || satisfiedAt(t, result, "conditional") != 3 {
		t.Fatalf("read commits %v, result = %+v", fixture.read, result)
	}
}

func TestCheckChangeFindsACheckThatMovedToAnotherWorkflow(t *testing.T) {
	// verify.yml supplied verify-rust on the gated commit. Later rust.yml does,
	// and verify.yml may go on running its other jobs.
	tests := []struct {
		name          string
		oldWorkflow   bool
		oldConclusion string
	}{
		{name: "old workflow is gone"},
		{name: "old workflow still passes", oldWorkflow: true, oldConclusion: "success"},
		{name: "old workflow is still running", oldWorkflow: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := &laterFixture{later: 9}
			fixture.add(0, laterVerifyPath, "failure", map[string]string{"verify-rust": "failure"})
			for position := 1; test.oldWorkflow && position <= 5; position++ {
				fixture.add(position, laterVerifyPath, test.oldConclusion, map[string]string{"verify-docs": test.oldConclusion})
			}
			fixture.add(6, ".github/workflows/rust.yml", "success", map[string]string{"verify-rust": "success"})
			result := fixture.check(t, "verify-rust")
			if result.Status != GitHubCheckGateStatusPassed || satisfiedAt(t, result, "verify-rust") != 6 {
				t.Fatalf("read commits %v, result = %+v", fixture.read, result)
			}
		})
	}
}
