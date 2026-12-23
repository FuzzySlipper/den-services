package review

import (
	"context"
	"fmt"
	"strings"
)

const (
	// maxLaterCommitPages is the most compare pages read for one gate.
	maxLaterCommitPages = 5
	// maxLaterCommitReads is the most later commits one pass reads check runs
	// for, whatever the number of missing checks and workflows.
	maxLaterCommitReads = 20
)

// refCommits are the commits of a ref after the gated one, nearest first and
// ending at the ref head. skipped counts commits left out because the ref has
// more of them than maxLaterCommitPages holds.
type refCommits struct {
	shas    []string
	skipped int
}

// laterCommitSearch chooses the later commits to read for the required checks
// the gated commit lacks. Each check gets its own nearest commits, so a check
// that passes often cannot hide one that passes rarely.
//
// The gate knows check names and Actions lists workflow paths. The search joins
// them through the check suite of every check run it sees: a workflow supplies
// the checks seen in its suites. For a check no workflow is known to supply, it
// reads the nearest pass of each workflow in turn, and a workflow whose pass has
// been read is not considered for the checks it did not supply.
type laterCommitSearch struct {
	commitSHA       string
	later           refCommits
	ownRuns         []githubWorkflowRunResponse
	runs            []githubWorkflowRunResponse
	actionsReadable bool
	limit           int

	pathBySuite map[int64]string
	suppliers   map[string]map[string]struct{}
	explored    map[string]struct{}
	read        map[string][]githubCheckRunResponse
	readsCutOff bool
}

// searchLaterCommits reads check runs on later commits of ref until every
// needed check has a pass there or no commit is left worth reading.
func (c *GitHubClient) searchLaterCommits(ctx context.Context, query GitHubChangeQuery, ref string, own []githubCheckRunResponse, needed []string) (*laterCommitSearch, error) {
	later, err := c.laterCommitsOnRef(ctx, query.Repository, query.CommitSHA, ref)
	if err != nil {
		return nil, err
	}
	runs, readable, err := c.branchWorkflowRuns(ctx, query.Repository, ref, query.CommitSHA)
	if err != nil {
		return nil, err
	}
	ownRuns := runs
	if readable && len(later.shas) > 1 && len(runs) > 0 && len(runs)%workflowRunPageSize == 0 {
		complete, ownReadable, err := c.commitWorkflowRuns(ctx, query.Repository, query.CommitSHA)
		if err != nil {
			return nil, err
		}
		if ownReadable {
			ownRuns = complete
		}
	}
	search := newLaterCommitSearch(query, later, ownRuns, runs, readable, own)
	for progressed := true; progressed; {
		progressed = false
		for _, name := range needed {
			if search.satisfied(name) {
				continue
			}
			sha, ok := search.next(name)
			if !ok {
				continue
			}
			if len(search.read) == maxLaterCommitReads {
				search.readsCutOff = true
				return search, nil
			}
			sha = search.keepLastReadForHead(sha)
			checkRuns, err := c.commitCheckRuns(ctx, query.Repository, sha)
			if err != nil {
				return nil, err
			}
			search.record(sha, checkRuns)
			progressed = true
		}
	}
	return search, nil
}

func newLaterCommitSearch(query GitHubChangeQuery, later refCommits, ownRuns []githubWorkflowRunResponse, runs []githubWorkflowRunResponse, actionsReadable bool, own []githubCheckRunResponse) *laterCommitSearch {
	search := &laterCommitSearch{
		commitSHA: query.CommitSHA, later: later, ownRuns: ownRuns, runs: runs,
		actionsReadable: actionsReadable, limit: query.LaterCommitLimit,
		pathBySuite: make(map[int64]string, len(runs)),
		suppliers:   make(map[string]map[string]struct{}),
		explored:    make(map[string]struct{}),
		read:        make(map[string][]githubCheckRunResponse),
	}
	for _, known := range [][]githubWorkflowRunResponse{ownRuns, runs} {
		for _, run := range known {
			if run.CheckSuiteID != 0 && run.Path != "" {
				search.pathBySuite[run.CheckSuiteID] = run.Path
			}
		}
	}
	search.learnSuppliers(own)
	return search
}

// next returns the commit to read next for the named check, or false when
// nothing more is worth reading. It goes through these in turn, passing runs
// before running ones because only a pass settles a check:
//
//  1. Workflows known to supply the check. They may have stopped doing so, so
//     the search goes on unless the check itself is seen running.
//  2. Workflows not explored yet.
//  3. Passing runs of any workflow, for a job only some of its runs have.
//  4. The ref head.
func (s *laterCommitSearch) next(name string) (string, bool) {
	if !s.actionsReadable {
		return s.firstUnread(laterCandidateCommits(s.commitSHA, s.later.shas, nil, nil, false, s.limit))
	}
	passing, running := passingAndRunning(workflowRunsByPath(s.runs, s.suppliers[name], true))
	if sha, ok := s.nextFromRuns(s.ownRuns, passing, running); ok {
		return sha, true
	}
	if s.seenRunning(name) {
		return "", false
	}
	passing, running = passingAndRunning(workflowRunsByPath(s.runs, s.explored, false))
	if sha, ok := s.nextFromRuns(s.ownRuns, passing, running); ok {
		return sha, true
	}
	passing, _ = passingAndRunning(s.runs)
	if sha, ok := s.nextFromRuns(nil, passing); ok {
		return sha, true
	}
	return s.firstUnread(s.later.shas[max(0, len(s.later.shas)-1):])
}

// nextFromRuns returns the first unread commit in the windows of the groups. A
// group with no run on a later commit has no window.
func (s *laterCommitSearch) nextFromRuns(ownRuns []githubWorkflowRunResponse, groups ...[]githubWorkflowRunResponse) (string, bool) {
	for _, group := range groups {
		if !containsAnyCommit(s.later.shas, usefulLaterCommits(group, nil)) {
			continue
		}
		if sha, ok := s.firstUnread(laterCandidateCommits(s.commitSHA, s.later.shas, ownRuns, group, true, s.limit)); ok {
			return sha, true
		}
	}
	return "", false
}

func (s *laterCommitSearch) seenRunning(name string) bool {
	running, _ := laterRunState(latestRunsPerCommit(s.commits()), name)
	return running != nil
}

// keepLastReadForHead swaps sha for an unread ref head when one read is left,
// so a check that passes on the head always satisfies the gate.
func (s *laterCommitSearch) keepLastReadForHead(sha string) string {
	if len(s.read) < maxLaterCommitReads-1 {
		return sha
	}
	if head, unread := s.firstUnread(s.later.shas[len(s.later.shas)-1:]); unread {
		return head
	}
	return sha
}

func (s *laterCommitSearch) firstUnread(candidates []string) (string, bool) {
	for _, sha := range candidates {
		if _, done := s.read[sha]; !done {
			return sha, true
		}
	}
	return "", false
}

// record stores the check runs read for sha and what they show about which
// workflow supplies which check.
func (s *laterCommitSearch) record(sha string, checkRuns []githubCheckRunResponse) {
	s.read[sha] = checkRuns
	s.learnSuppliers(checkRuns)
	for _, run := range s.runs {
		if run.Path != "" && strings.ToLower(run.HeadSHA) == sha && run.Status == "completed" && successfulGitHubConclusion(run.Conclusion) {
			s.explored[run.Path] = struct{}{}
		}
	}
}

func (s *laterCommitSearch) learnSuppliers(checkRuns []githubCheckRunResponse) {
	for _, run := range checkRuns {
		path, ok := s.pathBySuite[run.CheckSuite.ID]
		if !ok {
			continue
		}
		if s.suppliers[run.Name] == nil {
			s.suppliers[run.Name] = make(map[string]struct{})
		}
		s.suppliers[run.Name][path] = struct{}{}
	}
}

func (s *laterCommitSearch) satisfied(name string) bool {
	_, ok := firstLaterSuccess(latestRunsPerCommit(s.commits()), name)
	return ok
}

// commits returns the commits read so far, nearest first.
func (s *laterCommitSearch) commits() []commitCheckRuns {
	commits := make([]commitCheckRuns, 0, len(s.read))
	for _, sha := range s.later.shas {
		if runs, ok := s.read[sha]; ok {
			commits = append(commits, commitCheckRuns{SHA: sha, Runs: runs})
		}
	}
	return commits
}

// cutOff names the limits that left part of the search undone, or is empty
// when every later commit and workflow run was considered.
func (s *laterCommitSearch) cutOff() string {
	var limits []string
	if s.later.skipped > 0 {
		limits = append(limits, fmt.Sprintf("%d of %d later commits were not listed", s.later.skipped, s.later.skipped+len(s.later.shas)))
	}
	if s.runsCutOff() {
		limits = append(limits, fmt.Sprintf("only the newest %d workflow runs were listed", len(s.runs)))
	}
	if s.readsCutOff {
		limits = append(limits, fmt.Sprintf("checks were read on only %d later commits", len(s.read)))
	}
	if len(limits) == 0 {
		return ""
	}
	return "The search for passes on later commits was cut off: " + strings.Join(limits, ", ")
}

// runsCutOff reports whether paging stopped while the oldest run listed still
// belonged to a later commit, so older pages may hold more of their runs.
func (s *laterCommitSearch) runsCutOff() bool {
	if len(s.runs) < maxWorkflowRunPages*workflowRunPageSize {
		return false
	}
	oldest := map[string]struct{}{strings.ToLower(s.runs[len(s.runs)-1].HeadSHA): {}}
	return containsAnyCommit(s.later.shas, oldest)
}

// workflowRunsByPath keeps the runs whose workflow is in paths, or with listed
// false those whose workflow is not.
func workflowRunsByPath(runs []githubWorkflowRunResponse, paths map[string]struct{}, listed bool) []githubWorkflowRunResponse {
	var kept []githubWorkflowRunResponse
	for _, run := range runs {
		if _, ok := paths[run.Path]; ok == listed {
			kept = append(kept, run)
		}
	}
	return kept
}

// passingAndRunning splits runs into those that passed and those not finished,
// leaving out the rest.
func passingAndRunning(runs []githubWorkflowRunResponse) (passing []githubWorkflowRunResponse, running []githubWorkflowRunResponse) {
	for _, run := range runs {
		if run.Status != "completed" {
			running = append(running, run)
		} else if successfulGitHubConclusion(run.Conclusion) {
			passing = append(passing, run)
		}
	}
	return passing, running
}
