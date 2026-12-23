package review

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

type memoryStore struct {
	nextRoundID                int64
	nextFindingID              int64
	nextPacketID               int64
	nextFinalizationID         int64
	nextGitHubCheckGateID      int64
	nextGitHubCheckGateEventID int64
	rounds                     map[int64]*ReviewRound
	findings                   map[int64]*ReviewFinding
	packets                    map[int64]*ReviewPacket
	finalizations              map[int64]*ReviewFinalization
	githubCheckGates           map[int64]*GitHubCheckGate
	githubCheckGateEvents      map[int64]*GitHubCheckGateTerminalEvent
	failCompleteOnce           bool
}

func newMemoryStore() *memoryStore {
	return &memoryStore{
		nextRoundID: 1, nextFindingID: 1, nextPacketID: 1, nextFinalizationID: 1,
		nextGitHubCheckGateID: 1, nextGitHubCheckGateEventID: 1,
		rounds: map[int64]*ReviewRound{}, findings: map[int64]*ReviewFinding{}, packets: map[int64]*ReviewPacket{},
		finalizations:         map[int64]*ReviewFinalization{},
		githubCheckGates:      map[int64]*GitHubCheckGate{},
		githubCheckGateEvents: map[int64]*GitHubCheckGateTerminalEvent{},
	}
}

func (s *memoryStore) Ping(context.Context) error { return nil }

func (s *memoryStore) CreateRound(_ context.Context, round *ReviewRound) (*ReviewRound, error) {
	round.TargetKind = firstNonEmpty(round.TargetKind, ReviewTargetCodeDiff)
	var latest *ReviewRound
	for _, existing := range s.rounds {
		if existing.ProjectID == round.ProjectID && existing.TaskID == round.TaskID && (latest == nil || existing.RoundNumber > latest.RoundNumber) {
			latest = existing
		}
	}
	if latest != nil {
		round.RoundNumber = latest.RoundNumber + 1
	} else {
		round.RoundNumber = 1
	}
	round.ID = s.nextRoundID
	s.nextRoundID++
	stored := cloneReviewRound(round)
	s.rounds[stored.ID] = &stored
	copied := cloneReviewRound(&stored)
	return &copied, nil
}

func (s *memoryStore) ListRounds(_ context.Context, projectID string, taskID int64) ([]*ReviewRound, error) {
	var rounds []*ReviewRound
	for _, round := range s.rounds {
		if round.ProjectID == projectID && round.TaskID == taskID {
			copied := cloneReviewRound(round)
			rounds = append(rounds, &copied)
		}
	}
	sort.Slice(rounds, func(i, j int) bool {
		return rounds[i].RoundNumber < rounds[j].RoundNumber
	})
	return rounds, nil
}

func (s *memoryStore) ReuseOrCreateRound(ctx context.Context, round *ReviewRound) (*ReviewRound, error) {
	rounds, err := s.ListRounds(ctx, round.ProjectID, round.TaskID)
	if err != nil {
		return nil, err
	}
	if len(rounds) > 0 && answersRequest(rounds[len(rounds)-1], round) {
		return rounds[len(rounds)-1], nil
	}
	return s.CreateRound(ctx, round)
}

func (s *memoryStore) CreateRoundSuperseding(ctx context.Context, round *ReviewRound, supersedes int64, reason string) (*ReviewRound, error) {
	old := s.rounds[supersedes]
	if old == nil || old.ProjectID != round.ProjectID || old.TaskID != round.TaskID {
		return nil, supersessionError("supersedes_round must exist on the same task")
	}
	if old.Verdict == VerdictSuperseded {
		for _, current := range s.rounds {
			if sameReviewRequest(current, round) && old.VerdictNotes == supersessionNotes(current.ID, reason) {
				return current, nil
			}
		}
	}
	if old.Verdict != "" {
		return nil, supersessionError("supersedes_round already has a verdict")
	}
	for _, finding := range s.findings {
		if finding.ReviewRoundID == supersedes {
			return nil, supersessionError("supersedes_round already has findings")
		}
	}
	for _, finalization := range s.finalizations {
		if finalization.ReviewRoundID == supersedes {
			return nil, supersessionError("supersedes_round already has finalization")
		}
	}
	created, err := s.CreateRound(ctx, round)
	if err != nil {
		return nil, err
	}
	old.Verdict, old.VerdictBy, old.VerdictNotes = VerdictSuperseded, round.RequestedBy, supersessionNotes(created.ID, reason)
	old.VerdictAt, old.UpdatedAt = &round.RequestedAt, round.RequestedAt
	return created, nil
}

func (s *memoryStore) ListPipelineReviewStates(_ context.Context, projectID string, taskIDs []int64) (map[int64]ReviewPipelineState, error) {
	wanted := make(map[int64]struct{}, len(taskIDs))
	for _, taskID := range taskIDs {
		wanted[taskID] = struct{}{}
	}
	states := make(map[int64]ReviewPipelineState, len(taskIDs))
	for _, round := range s.rounds {
		if round.ProjectID != projectID {
			continue
		}
		if _, ok := wanted[round.TaskID]; !ok {
			continue
		}
		state := states[round.TaskID]
		if state.Round == nil || round.RoundNumber > state.Round.RoundNumber ||
			(round.RoundNumber == state.Round.RoundNumber && round.ID > state.Round.ID) {
			copied := cloneReviewRound(round)
			state.Round = &copied
			states[round.TaskID] = state
		}
	}
	for _, gate := range s.githubCheckGates {
		if gate.ProjectID != projectID {
			continue
		}
		if _, ok := wanted[gate.TaskID]; !ok {
			continue
		}
		state := states[gate.TaskID]
		if state.Gate == nil || gate.CreatedAt.After(state.Gate.CreatedAt) ||
			(gate.CreatedAt.Equal(state.Gate.CreatedAt) && gate.ID > state.Gate.ID) {
			copied := *gate
			state.Gate = &copied
			states[gate.TaskID] = state
		}
	}
	return states, nil
}

func (s *memoryStore) GetRound(_ context.Context, id int64) (*ReviewRound, error) {
	round, ok := s.rounds[id]
	if !ok {
		return nil, notFound(fmt.Errorf("%w: %d", ErrMissingRound, id), "round_not_found")
	}
	copied := cloneReviewRound(round)
	return &copied, nil
}

func cloneReviewRound(round *ReviewRound) ReviewRound {
	copied := *round
	copied.TestsRun = append([]string(nil), round.TestsRun...)
	copied.CampaignChildren = append([]CampaignReviewChild(nil), round.CampaignChildren...)
	copied.CampaignRepositories = append([]CampaignRepository(nil), round.CampaignRepositories...)
	return copied
}

func (s *memoryStore) SetVerdict(_ context.Context, id int64, verdict string, decidedBy string, notes string, decidedAt time.Time) (*ReviewRound, error) {
	round, ok := s.rounds[id]
	if !ok {
		return nil, notFound(fmt.Errorf("%w: %d", ErrMissingRound, id), "round_not_found")
	}
	round.Verdict = verdict
	round.VerdictBy = decidedBy
	round.VerdictNotes = notes
	round.VerdictAt = &decidedAt
	round.UpdatedAt = decidedAt
	copied := cloneReviewRound(round)
	return &copied, nil
}

func (s *memoryStore) CreateFinding(_ context.Context, finding *ReviewFinding) (*ReviewFinding, error) {
	if round := s.rounds[finding.ReviewRoundID]; round != nil && round.Verdict == VerdictSuperseded {
		return nil, conflict(ErrStaleReviewRound, "stale_review_round")
	}
	nextNumber := 1
	for _, existing := range s.findings {
		if existing.ProjectID == finding.ProjectID && existing.TaskID == finding.TaskID && existing.FindingNumber >= nextNumber {
			nextNumber = existing.FindingNumber + 1
		}
	}
	finding.ID = s.nextFindingID
	s.nextFindingID++
	finding.FindingNumber = nextNumber
	finding.FindingKey = fmt.Sprintf("R%d-%d", finding.TaskID, nextNumber)
	stored := *finding
	s.findings[stored.ID] = &stored
	copied := stored
	return &copied, nil
}

func (s *memoryStore) ListFindings(_ context.Context, query ListFindingsQuery) ([]*ReviewFinding, error) {
	var findings []*ReviewFinding
	for _, finding := range s.findings {
		if finding.ProjectID != query.ProjectID || finding.TaskID != query.TaskID {
			continue
		}
		if query.ReviewRoundID != nil && finding.ReviewRoundID != *query.ReviewRoundID {
			continue
		}
		if len(query.Statuses) > 0 && !contains(query.Statuses, finding.Status) {
			continue
		}
		if query.Resolved != nil && resolvedStatus(finding.Status) != *query.Resolved {
			continue
		}
		copied := *finding
		findings = append(findings, &copied)
	}
	return findings, nil
}

func (s *memoryStore) GetFinding(_ context.Context, id int64) (*ReviewFinding, error) {
	finding, ok := s.findings[id]
	if !ok {
		return nil, notFound(fmt.Errorf("%w: %d", ErrMissingFinding, id), "finding_not_found")
	}
	copied := *finding
	return &copied, nil
}

func (s *memoryStore) RespondToFinding(_ context.Context, id int64, response FindingResponseUpdate, updatedAt time.Time) (*ReviewFinding, error) {
	finding, ok := s.findings[id]
	if !ok {
		return nil, notFound(fmt.Errorf("%w: %d", ErrMissingFinding, id), "finding_not_found")
	}
	finding.ResponseBy = response.RespondedBy
	finding.ResponseNotes = response.ResponseNotes
	finding.ResponseAt = &updatedAt
	if response.Status != "" {
		finding.Status = response.Status
		finding.StatusUpdatedBy = response.RespondedBy
		finding.StatusNotes = response.StatusNotes
		finding.StatusUpdatedAt = &updatedAt
		finding.FollowUpTaskID = response.FollowUpTaskID
	}
	finding.UpdatedAt = updatedAt
	copied := *finding
	return &copied, nil
}

func (s *memoryStore) SetFindingStatus(_ context.Context, id int64, update FindingStatusUpdate, updatedAt time.Time) (*ReviewFinding, error) {
	finding, ok := s.findings[id]
	if !ok {
		return nil, notFound(fmt.Errorf("%w: %d", ErrMissingFinding, id), "finding_not_found")
	}
	finding.Status = update.Status
	finding.StatusUpdatedBy = update.UpdatedBy
	finding.StatusNotes = update.Notes
	finding.StatusUpdatedAt = &updatedAt
	if update.Status == StatusSplitToFollowUp {
		finding.FollowUpTaskID = update.FollowUpTaskID
	} else {
		finding.FollowUpTaskID = nil
	}
	finding.UpdatedAt = updatedAt
	copied := *finding
	return &copied, nil
}

func (s *memoryStore) StorePacket(_ context.Context, packet *ReviewPacket) (*ReviewPacket, error) {
	for _, existing := range s.packets {
		if packet.IdempotencyKey != "" && existing.ProjectID == packet.ProjectID && existing.IdempotencyKey == packet.IdempotencyKey {
			if existing.delivered() {
				copied := *existing
				return &copied, nil
			}
			existing.MessageID = packet.MessageID
			existing.FrontMatter = packet.FrontMatter
			existing.TypedEnvelope = packet.TypedEnvelope
			existing.MarkdownBody = packet.MarkdownBody
			existing.SourceMarkdown = packet.SourceMarkdown
			existing.ValidationStatus = packet.ValidationStatus
			existing.ValidationErrors = packet.ValidationErrors
			existing.AcceptedAt = packet.AcceptedAt
			copied := *existing
			return &copied, nil
		}
	}
	packet.ID = s.nextPacketID
	s.nextPacketID++
	stored := *packet
	s.packets[stored.ID] = &stored
	copied := stored
	return &copied, nil
}

func (s *memoryStore) GetPacketByIdempotency(_ context.Context, projectID string, idempotencyKey string) (*ReviewPacket, error) {
	for _, packet := range s.packets {
		if packet.ProjectID == projectID && packet.IdempotencyKey == idempotencyKey {
			copied := *packet
			return &copied, nil
		}
	}
	return nil, nil
}

func (s *memoryStore) GetPacket(_ context.Context, id int64) (*ReviewPacket, error) {
	packet, ok := s.packets[id]
	if !ok {
		return nil, notFound(fmt.Errorf("review packet not found: %d", id), "packet_not_found")
	}
	copied := *packet
	return &copied, nil
}

func (s *memoryStore) GetReviewFindingsPacketForRound(_ context.Context, roundID int64) (*ReviewPacket, error) {
	var selected *ReviewPacket
	for _, packet := range s.packets {
		if packet.ReviewRoundID == nil || *packet.ReviewRoundID != roundID || packet.PacketKind != PacketKindReviewFindings {
			continue
		}
		if selected == nil || packet.MessageID != nil && selected.MessageID == nil || packet.ID > selected.ID {
			copied := *packet
			selected = &copied
		}
	}
	return selected, nil
}

func (s *memoryStore) GetFinalizationByRound(_ context.Context, roundID int64) (*ReviewFinalization, error) {
	for _, finalization := range s.finalizations {
		if finalization.ReviewRoundID == roundID {
			copied := *finalization
			return &copied, nil
		}
	}
	return nil, nil
}

func (s *memoryStore) BeginFinalization(
	ctx context.Context,
	finalization *ReviewFinalization,
	packet *ReviewPacket,
	mutation FinalizationMutation,
	decidedAt time.Time,
) (*ReviewFinalization, *ReviewPacket, *ReviewRound, error) {
	existing, err := s.GetFinalizationByRound(ctx, finalization.ReviewRoundID)
	if err != nil {
		return nil, nil, nil, err
	}
	if existing != nil {
		if !finalizationMaterialsMatch(existing, finalization) {
			return nil, nil, nil, conflict(ErrFinalizationConflict, "review_finalization_conflict")
		}
		storedPacket, packetErr := s.GetPacket(ctx, existing.PacketID)
		round, roundErr := s.GetRound(ctx, existing.ReviewRoundID)
		return existing, storedPacket, round, errors.Join(packetErr, roundErr)
	}
	round, err := s.GetRound(ctx, finalization.ReviewRoundID)
	if err != nil {
		return nil, nil, nil, err
	}
	rounds, err := s.ListRounds(ctx, round.ProjectID, round.TaskID)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(rounds) == 0 || rounds[len(rounds)-1].ID != round.ID {
		currentID := int64(0)
		if len(rounds) > 0 {
			currentID = rounds[len(rounds)-1].ID
		}
		return nil, nil, nil, conflict(fmt.Errorf("%w: round %d is superseded by current round %d", ErrStaleReviewRound, round.ID, currentID), "stale_review_round")
	}
	if round.Verdict != "" && (round.Verdict != finalization.Verdict ||
		round.VerdictBy != "" && round.VerdictBy != finalization.DecidedBy) {
		return nil, nil, nil, conflict(ErrFinalizationConflict, "review_finalization_conflict")
	}
	if err := s.applyFinalizationMutation(ctx, round, finalization, mutation, decidedAt); err != nil {
		return nil, nil, nil, err
	}
	if len(mutation.PriorFindingResolutions) > 0 || len(mutation.NewFindings) > 0 {
		roundFindings, err := s.ListFindings(ctx, ListFindingsQuery{ProjectID: round.ProjectID, TaskID: round.TaskID, ReviewRoundID: &round.ID})
		if err != nil {
			return nil, nil, nil, err
		}
		allFindings, err := s.ListFindings(ctx, ListFindingsQuery{ProjectID: round.ProjectID, TaskID: round.TaskID})
		if err != nil {
			return nil, nil, nil, err
		}
		decidedRound := *round
		decidedRound.Verdict = finalization.Verdict
		decidedRound.VerdictBy = finalization.DecidedBy
		decidedRound.VerdictNotes = finalization.Notes
		decidedRound.VerdictAt = &decidedAt
		decidedRound.UpdatedAt = decidedAt
		packet = reviewFindingsPacket(&decidedRound, roundFindings, unresolvedFindingSummaries(allFindings), PostReviewFindingsRequest{
			ReviewRoundID: round.ID, Sender: finalization.DecidedBy, ThreadID: finalization.ThreadID, Notes: finalization.Notes,
			RunID: finalization.RunID, SubagentRole: finalization.SubagentRole,
		})
		packet.IdempotencyKey = firstNonEmpty(packet.IdempotencyKey, finalization.PacketIdempotencyKey)
	}
	storedPacket, err := s.GetReviewFindingsPacketForRound(ctx, finalization.ReviewRoundID)
	if len(mutation.PriorFindingResolutions) > 0 || len(mutation.NewFindings) > 0 {
		storedPacket = nil
	}
	if err != nil {
		return nil, nil, nil, err
	}
	if storedPacket == nil {
		packet.ValidationStatus = PacketStatusPendingMessageAppend
		storedPacket, err = s.StorePacket(ctx, packet)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	round, err = s.SetVerdict(ctx, round.ID, finalization.Verdict, finalization.DecidedBy, finalization.Notes, decidedAt)
	if err != nil {
		return nil, nil, nil, err
	}
	finalization.ID = s.nextFinalizationID
	s.nextFinalizationID++
	finalization.PacketID = storedPacket.ID
	if finalization.MaterialDigest == "" {
		finalization.MaterialDigest = finalization.IdempotencyKey
	}
	finalization.PacketIdempotencyKey = storedPacket.IdempotencyKey
	if storedPacket.MessageID != nil {
		finalization.MessageID = storedPacket.MessageID
		finalization.PacketPostedAt = storedPacket.AcceptedAt
		if finalization.PacketPostedAt == nil {
			finalization.PacketPostedAt = &decidedAt
		}
		finalization.State = FinalizationStatePacketPosted
	}
	stored := *finalization
	s.finalizations[stored.ID] = &stored
	copied := stored
	return &copied, storedPacket, round, nil
}

func (s *memoryStore) applyFinalizationMutation(ctx context.Context, round *ReviewRound, finalization *ReviewFinalization, mutation FinalizationMutation, now time.Time) error {
	for _, resolution := range mutation.PriorFindingResolutions {
		finding, ok := s.findings[resolution.FindingID]
		if !ok || finding.TaskID != round.TaskID || finding.ProjectID != round.ProjectID {
			return notFound(fmt.Errorf("finding %d does not belong to this task", resolution.FindingID), "finding_not_found")
		}
		finding.ResponseBy = finalization.DecidedBy
		finding.ResponseNotes = resolution.VerificationNote
		finding.ResponseAt = &now
		finding.Status = resolution.Status
		finding.StatusUpdatedBy = finalization.DecidedBy
		finding.StatusNotes = resolution.VerificationNote
		finding.StatusUpdatedAt = &now
		finding.UpdatedAt = now
	}
	for _, input := range mutation.NewFindings {
		finding := &ReviewFinding{
			ProjectID: round.ProjectID, TaskID: round.TaskID, ReviewRoundID: round.ID, RoundNumber: round.RoundNumber,
			CreatedBy: finalization.DecidedBy, Category: input.Category, Summary: input.Summary, Notes: input.Notes,
			FileReferences: input.FileReferences, TestCommands: input.TestCommands, Status: StatusOpen,
			RunID: finalization.RunID, SubagentRole: finalization.SubagentRole, CreatedAt: now, UpdatedAt: now,
		}
		if _, err := s.CreateFinding(ctx, finding); err != nil {
			return err
		}
	}
	return nil
}

func (s *memoryStore) MarkFinalizationPacketPosted(
	_ context.Context,
	id int64,
	messageID int64,
	postedAt time.Time,
) (*ReviewFinalization, *ReviewPacket, error) {
	finalization, ok := s.finalizations[id]
	if !ok {
		return nil, nil, notFound(fmt.Errorf("review finalization not found: %d", id), "review_finalization_not_found")
	}
	packet := s.packets[finalization.PacketID]
	packet.MessageID = &messageID
	packet.ValidationStatus = PacketStatusAccepted
	if packet.AcceptedAt == nil {
		packet.AcceptedAt = &postedAt
	}
	if finalization.MessageID == nil {
		finalization.MessageID = &messageID
	}
	firstCheckpoint := finalization.PacketPostedAt == nil
	if firstCheckpoint {
		finalization.PacketPostedAt = &postedAt
	}
	if finalization.State != FinalizationStateComplete {
		finalization.State = FinalizationStatePacketPosted
	}
	finalization.LastError = ""
	finalization.LastErrorStep = ""
	if firstCheckpoint && finalization.MessageAttempts == 0 {
		finalization.MessageAttempts = 1
	}
	finalization.UpdatedAt = postedAt
	finalizationCopy := *finalization
	packetCopy := *packet
	return &finalizationCopy, &packetCopy, nil
}

func (s *memoryStore) MarkFinalizationTaskTransitioned(_ context.Context, id int64, transitionedAt time.Time) (*ReviewFinalization, error) {
	finalization, ok := s.finalizations[id]
	if !ok {
		return nil, notFound(fmt.Errorf("review finalization not found: %d", id), "review_finalization_not_found")
	}
	firstCheckpoint := finalization.TaskTransitionedAt == nil
	if firstCheckpoint {
		finalization.TaskTransitionedAt = &transitionedAt
	}
	if finalization.State != FinalizationStateComplete {
		finalization.State = FinalizationStateTaskTransitioned
	}
	finalization.LastError = ""
	finalization.LastErrorStep = ""
	if firstCheckpoint && finalization.TaskTransitionAttempts == 0 {
		finalization.TaskTransitionAttempts = 1
	}
	finalization.UpdatedAt = transitionedAt
	copied := *finalization
	return &copied, nil
}

func (s *memoryStore) CompleteFinalization(_ context.Context, id int64, completedAt time.Time) (*ReviewFinalization, error) {
	if s.failCompleteOnce {
		s.failCompleteOnce = false
		return nil, errors.New("completion checkpoint failed")
	}
	finalization, ok := s.finalizations[id]
	if !ok {
		return nil, notFound(fmt.Errorf("review finalization not found: %d", id), "review_finalization_not_found")
	}
	if finalization.PacketPostedAt == nil || finalization.TaskTransitionedAt == nil {
		return nil, conflict(errors.New("review finalization is missing a delivery checkpoint"), "review_finalization_incomplete")
	}
	finalization.State = FinalizationStateComplete
	if finalization.CompletedAt == nil {
		finalization.CompletedAt = &completedAt
	}
	finalization.LastError = ""
	finalization.LastErrorStep = ""
	finalization.UpdatedAt = completedAt
	copied := *finalization
	return &copied, nil
}

func (s *memoryStore) RecordFinalizationError(
	_ context.Context,
	id int64,
	step string,
	message string,
	attemptedAt time.Time,
) (*ReviewFinalization, error) {
	finalization, ok := s.finalizations[id]
	if !ok {
		return nil, notFound(fmt.Errorf("review finalization not found: %d", id), "review_finalization_not_found")
	}
	stepComplete := finalization.State == FinalizationStateComplete ||
		step == FinalizationStepPacketDelivery && finalization.PacketPostedAt != nil ||
		step == FinalizationStepTaskTransition && finalization.TaskTransitionedAt != nil ||
		step == FinalizationStepCompletion && finalization.CompletedAt != nil
	if !stepComplete {
		finalization.State = FinalizationStateRetryableError
		finalization.LastErrorStep = step
		finalization.LastError = message
	}
	if step == FinalizationStepPacketDelivery && finalization.MessageAttempts == 0 {
		finalization.MessageAttempts = 1
	}
	if step == FinalizationStepTaskTransition && finalization.TaskTransitionAttempts == 0 {
		finalization.TaskTransitionAttempts = 1
	}
	finalization.UpdatedAt = attemptedAt
	copied := *finalization
	return &copied, nil
}

func (s *memoryStore) WorkflowSummary(ctx context.Context, projectID string, taskID int64) (WorkflowSummary, error) {
	rounds, err := s.ListRounds(ctx, projectID, taskID)
	if err != nil {
		return WorkflowSummary{}, err
	}
	findings, err := s.ListFindings(ctx, ListFindingsQuery{ProjectID: projectID, TaskID: taskID})
	if err != nil {
		return WorkflowSummary{}, err
	}
	return buildWorkflowSummary(rounds, findings), nil
}

func (s *memoryStore) RegisterGitHubCheckGate(_ context.Context, gate *GitHubCheckGate, now time.Time) (*GitHubCheckGate, []*GitHubCheckGate, error) {
	var superseded []*GitHubCheckGate
	for _, existing := range s.githubCheckGates {
		if existing.ProjectID == gate.ProjectID && existing.TaskID == gate.TaskID && existing.CommitSHA != gate.CommitSHA && existing.Status == GitHubCheckGateStatusPending {
			existing.Status = GitHubCheckGateStatusSuperseded
			existing.CompletedAt = &now
			existing.Summary = "Superseded by newer commit " + gate.CommitSHA
			existing.TerminalReason = GitHubCheckTerminalReasonSuperseded
			existing.EvidenceMessageStatus = GitHubCheckEvidenceStatusPending
			existing.EvidenceMessageError = ""
			existing.UpdatedAt = now
			s.recordGitHubCheckGateEvent(existing, now)
			copied := *existing
			superseded = append(superseded, &copied)
		}
	}
	for _, existing := range s.githubCheckGates {
		if existing.ProjectID == gate.ProjectID && existing.TaskID == gate.TaskID && existing.CommitSHA == gate.CommitSHA {
			existing.Repository = gate.Repository
			if existing.Status == GitHubCheckGateStatusPending {
				existing.Ref = gate.Ref
				existing.RequiredChecks = gate.RequiredChecks
				existing.PollIntervalSeconds = gate.PollIntervalSeconds
				existing.NextPollAt = gate.NextPollAt
			}
			existing.RequestedBy = gate.RequestedBy
			existing.AgentProfile = gate.AgentProfile
			existing.AgentInstanceID = gate.AgentInstanceID
			existing.SessionKey = gate.SessionKey
			existing.StatusURL = gate.StatusURL
			existing.UpdatedAt = now
			copied := *existing
			return &copied, superseded, nil
		}
	}
	gate.ID = s.nextGitHubCheckGateID
	s.nextGitHubCheckGateID++
	gate.Attempt = 1
	gate.EvidenceMessageStatus = GitHubCheckEvidenceStatusNotRequired
	stored := *gate
	s.githubCheckGates[stored.ID] = &stored
	copied := stored
	return &copied, superseded, nil
}

func (s *memoryStore) GetGitHubCheckGate(_ context.Context, projectID string, taskID int64, commitSHA string) (*GitHubCheckGate, error) {
	for _, gate := range s.githubCheckGates {
		if gate.ProjectID == projectID && gate.TaskID == taskID && gate.CommitSHA == commitSHA {
			copied := *gate
			return &copied, nil
		}
	}
	return nil, notFound(fmt.Errorf("github check gate not found for task %d commit %s", taskID, commitSHA), "github_check_gate_not_found")
}

func (s *memoryStore) ListGitHubCheckGateEvents(_ context.Context, query ListGitHubCheckGateEventsQuery) ([]*GitHubCheckGateTerminalEvent, error) {
	ids := make([]int, 0, len(s.githubCheckGateEvents))
	for id := range s.githubCheckGateEvents {
		ids = append(ids, int(id))
	}
	sort.Ints(ids)
	events := make([]*GitHubCheckGateTerminalEvent, 0)
	for _, rawID := range ids {
		event := s.githubCheckGateEvents[int64(rawID)]
		if event.ProjectID != query.ProjectID || event.ID <= query.AfterID || (query.TaskID != 0 && event.TaskID != query.TaskID) {
			continue
		}
		copied := *event
		events = append(events, &copied)
		if len(events) == query.Limit {
			break
		}
	}
	return events, nil
}

func (s *memoryStore) ListPendingGitHubCheckGates(_ context.Context, now time.Time, limit int) ([]*GitHubCheckGate, error) {
	var gates []*GitHubCheckGate
	for _, gate := range s.githubCheckGates {
		if gate.Status == GitHubCheckGateStatusPending && !gate.NextPollAt.After(now) {
			copied := *gate
			gates = append(gates, &copied)
			if len(gates) == limit {
				break
			}
		}
	}
	return gates, nil
}

func (s *memoryStore) ListGitHubCheckGatesPendingEvidence(_ context.Context, limit int) ([]*GitHubCheckGate, error) {
	var gates []*GitHubCheckGate
	for _, gate := range s.githubCheckGates {
		if terminalGitHubCheckGateStatus(gate.Status) &&
			(gate.EvidenceMessageStatus == GitHubCheckEvidenceStatusPending || gate.EvidenceMessageStatus == GitHubCheckEvidenceStatusError) {
			copied := *gate
			gates = append(gates, &copied)
			if len(gates) == limit {
				break
			}
		}
	}
	return gates, nil
}

func (s *memoryStore) CompleteGitHubCheckGate(_ context.Context, id int64, status string, result GitHubCheckResult, checkedAt time.Time) (*GitHubCheckGate, bool, error) {
	gate, ok := s.githubCheckGates[id]
	if !ok {
		return nil, false, notFound(fmt.Errorf("github check gate not found: %d", id), "github_check_gate_not_found")
	}
	if gate.Status != GitHubCheckGateStatusPending {
		copied := *gate
		return &copied, false, nil
	}
	gate.Status = status
	gate.Summary = result.Summary
	gate.FailureSummary = result.FailureSummary
	gate.CheckRuns = normalizedGitHubCheckRuns(result.CheckRuns)
	gate.ObservedCheckRuns = result.ObservedCheckRuns
	gate.MissingRequiredChecks = result.MissingRequiredChecks
	gate.TerminalReason = result.TerminalReason
	gate.LastCheckedAt = &checkedAt
	if terminalGitHubCheckGateStatus(status) {
		gate.CompletedAt = &checkedAt
		gate.EvidenceMessageStatus = GitHubCheckEvidenceStatusPending
		gate.EvidenceMessageError = ""
		s.recordGitHubCheckGateEvent(gate, checkedAt)
	} else {
		gate.NextPollAt = checkedAt.Add(time.Duration(gate.PollIntervalSeconds) * time.Second)
	}
	gate.UpdatedAt = checkedAt
	copied := *gate
	return &copied, true, nil
}

func (s *memoryStore) recordGitHubCheckGateEvent(gate *GitHubCheckGate, createdAt time.Time) {
	for _, event := range s.githubCheckGateEvents {
		if event.GateID == gate.ID && event.Attempt == gate.Attempt {
			return
		}
	}
	completedAt := createdAt
	if gate.CompletedAt != nil {
		completedAt = *gate.CompletedAt
	}
	event := &GitHubCheckGateTerminalEvent{
		ID: s.nextGitHubCheckGateEventID, Schema: GitHubCheckGateTerminalEventSchema,
		SchemaVersion: GitHubCheckGateTerminalEventSchemaVersion, GateID: gate.ID, Attempt: gate.Attempt,
		ProjectID: gate.ProjectID, TaskID: gate.TaskID, Repository: gate.Repository, CommitSHA: gate.CommitSHA,
		Ref: gate.Ref, Status: gate.Status, TerminalReason: gate.TerminalReason, RequiredChecks: gate.RequiredChecks,
		CheckRuns: normalizedGitHubCheckRuns(gate.CheckRuns), ObservedCheckRuns: gate.ObservedCheckRuns, MissingRequiredChecks: gate.MissingRequiredChecks,
		Summary: gate.Summary, FailureSummary: gate.FailureSummary, RequestedBy: gate.RequestedBy,
		AgentProfile: gate.AgentProfile, AgentInstanceID: gate.AgentInstanceID, SessionKey: gate.SessionKey,
		GateCreatedAt: gate.CreatedAt, CompletedAt: completedAt, CreatedAt: createdAt,
	}
	s.nextGitHubCheckGateEventID++
	s.githubCheckGateEvents[event.ID] = event
}

func normalizedGitHubCheckRuns(runs []GitHubCheckRun) []GitHubCheckRun {
	if runs == nil {
		return []GitHubCheckRun{}
	}
	return runs
}

func (s *memoryStore) ReopenGitHubCheckGate(_ context.Context, req ReopenGitHubCheckGateRequest, now time.Time) (*GitHubCheckGate, bool, error) {
	gate, ok := s.githubCheckGates[req.ID]
	if !ok {
		return nil, false, notFound(fmt.Errorf("github check gate not found: %d", req.ID), "github_check_gate_not_found")
	}
	if gate.Attempt != req.Attempt || !reopenableGitHubCheckGateStatus(gate.Status) {
		copied := *gate
		return &copied, false, nil
	}
	gate.Status = GitHubCheckGateStatusPending
	gate.Attempt++
	gate.RequiredChecks = req.RequiredChecks
	gate.Ref = req.Ref
	gate.TimeoutAt = req.TimeoutAt
	gate.PollIntervalSeconds = req.PollIntervalSeconds
	gate.NextPollAt = now
	gate.CompletedAt = nil
	gate.TerminalReason = ""
	gate.FailureSummary = ""
	gate.Summary = "Re-evaluating after re-registration."
	gate.EvidenceMessageStatus = GitHubCheckEvidenceStatusNotRequired
	gate.EvidenceMessageID = nil
	gate.EvidenceMessageError = ""
	gate.EvidenceMessageAttemptedAt = nil
	gate.UpdatedAt = now
	copied := *gate
	return &copied, true, nil
}

func (s *memoryStore) DelayGitHubCheckGate(_ context.Context, id int64, result GitHubCheckResult, nextPollAt time.Time, checkedAt time.Time) (*GitHubCheckGate, bool, error) {
	gate, ok := s.githubCheckGates[id]
	if !ok {
		return nil, false, notFound(fmt.Errorf("github check gate not found: %d", id), "github_check_gate_not_found")
	}
	if gate.Status != GitHubCheckGateStatusPending {
		copied := *gate
		return &copied, false, nil
	}
	gate.Summary = result.Summary
	gate.FailureSummary = result.FailureSummary
	gate.CheckRuns = normalizedGitHubCheckRuns(result.CheckRuns)
	gate.ObservedCheckRuns = result.ObservedCheckRuns
	gate.MissingRequiredChecks = result.MissingRequiredChecks
	gate.TerminalReason = result.TerminalReason
	gate.LastCheckedAt = &checkedAt
	gate.NextPollAt = nextPollAt
	gate.UpdatedAt = checkedAt
	copied := *gate
	return &copied, true, nil
}

func (s *memoryStore) MarkGitHubCheckGateEvidencePosted(_ context.Context, id int64, messageID int64, at time.Time) (*GitHubCheckGate, error) {
	gate, ok := s.githubCheckGates[id]
	if !ok {
		return nil, notFound(fmt.Errorf("github check gate not found: %d", id), "github_check_gate_not_found")
	}
	gate.EvidenceMessageStatus = GitHubCheckEvidenceStatusPosted
	gate.EvidenceMessageID = &messageID
	gate.EvidenceMessageError = ""
	gate.EvidenceMessageAttemptedAt = &at
	gate.UpdatedAt = at
	copied := *gate
	return &copied, nil
}

func (s *memoryStore) RecordGitHubCheckGateEvidenceError(_ context.Context, id int64, messageError string, at time.Time) (*GitHubCheckGate, error) {
	gate, ok := s.githubCheckGates[id]
	if !ok {
		return nil, notFound(fmt.Errorf("github check gate not found: %d", id), "github_check_gate_not_found")
	}
	gate.EvidenceMessageStatus = GitHubCheckEvidenceStatusError
	gate.EvidenceMessageError = messageError
	gate.EvidenceMessageAttemptedAt = &at
	gate.UpdatedAt = at
	copied := *gate
	return &copied, nil
}

func (s *memoryStore) TimeoutGitHubCheckGate(ctx context.Context, id int64, checkedAt time.Time) (*GitHubCheckGate, bool, error) {
	gate, ok := s.githubCheckGates[id]
	if !ok {
		return nil, false, notFound(fmt.Errorf("github check gate not found: %d", id), "github_check_gate_not_found")
	}
	return s.CompleteGitHubCheckGate(ctx, id, GitHubCheckGateStatusTimedOut, GitHubCheckResult{
		Status: GitHubCheckGateStatusTimedOut, Summary: "GitHub check gate timed out before all required checks passed.",
		TerminalReason: GitHubCheckTerminalReasonTimedOut, CheckRuns: gate.CheckRuns,
		ObservedCheckRuns: gate.ObservedCheckRuns, MissingRequiredChecks: gate.MissingRequiredChecks,
	}, checkedAt)
}

func replace(value string, old string, next string) string {
	return strings.Replace(value, old, next, 1)
}
