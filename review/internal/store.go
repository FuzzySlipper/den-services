package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct {
	pool *pgxpool.Pool
}

func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

func (s *Store) Ping(ctx context.Context) error {
	if err := s.pool.Ping(ctx); err != nil {
		return fmt.Errorf("pinging review store: %w", err)
	}
	return nil
}

func (s *Store) CreateRound(ctx context.Context, round *ReviewRound) (*ReviewRound, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("beginning create review round: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, lockReviewTaskSQL, round.ProjectID, round.TaskID); err != nil {
		return nil, fmt.Errorf("locking review task for round creation: %w", err)
	}
	created, err := createRoundTx(ctx, tx, round)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing review round: %w", err)
	}
	return created, nil
}

// ReuseOrCreateRound returns the task's latest round if it answers this
// request, and creates a round otherwise. The task lock covers both steps, so
// identical requests that overlap get the same round.
func (s *Store) ReuseOrCreateRound(ctx context.Context, round *ReviewRound) (*ReviewRound, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("beginning review round request: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, lockReviewTaskSQL, round.ProjectID, round.TaskID); err != nil {
		return nil, fmt.Errorf("locking review task for round request: %w", err)
	}
	current, err := scanRound(tx.QueryRow(ctx, currentRoundForUpdateSQL, round.ProjectID, round.TaskID))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("loading current review round: %w", err)
	}
	if err == nil && answersRequest(current, round) {
		return current, nil
	}
	created, err := createRoundTx(ctx, tx, round)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing requested review round: %w", err)
	}
	return created, nil
}

// CreateRoundSuperseding serializes with finding creation and finalization on
// the task lock. Closing the old round and creating its replacement are atomic;
// the service posts the replacement request (and reason) after commit.
func (s *Store) CreateRoundSuperseding(ctx context.Context, round *ReviewRound, supersedes int64, reason string) (*ReviewRound, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("beginning review supersession: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, lockReviewTaskSQL, round.ProjectID, round.TaskID); err != nil {
		return nil, fmt.Errorf("locking task for review supersession: %w", err)
	}
	old, err := scanRound(tx.QueryRow(ctx, getRoundForUpdateSQL, supersedes))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, supersessionError("supersedes_round does not exist")
	}
	if err != nil {
		return nil, fmt.Errorf("loading superseded review round: %w", err)
	}
	if old.ProjectID != round.ProjectID || old.TaskID != round.TaskID {
		return nil, supersessionError("supersedes_round must belong to the same task")
	}
	if old.Verdict == VerdictSuperseded {
		current, err := scanRound(tx.QueryRow(ctx, currentRoundForUpdateSQL, round.ProjectID, round.TaskID))
		if err != nil {
			return nil, err
		}
		if sameReviewRequest(current, round) && old.VerdictNotes == supersessionNotes(current.ID, reason) {
			return current, nil
		}
	}
	if old.Verdict != "" {
		return nil, supersessionError("supersedes_round already has a verdict")
	}
	var reviewed bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from den_review.review_findings where review_round_id = $1) or exists(select 1 from den_review.review_finalizations where review_round_id = $1)`, supersedes).Scan(&reviewed); err != nil {
		return nil, fmt.Errorf("checking superseded round review evidence: %w", err)
	}
	if reviewed {
		return nil, supersessionError("supersedes_round already has review findings or finalization")
	}
	created, err := createRoundTx(ctx, tx, round)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, setVerdictSQL, old.ID, VerdictSuperseded, round.RequestedBy, supersessionNotes(created.ID, reason), round.RequestedAt, round.RequestedAt); err != nil {
		return nil, fmt.Errorf("closing superseded review round: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing review supersession: %w", err)
	}
	return created, nil
}

func createRoundTx(ctx context.Context, tx pgx.Tx, round *ReviewRound) (*ReviewRound, error) {
	var roundNumber int
	err := tx.QueryRow(ctx, latestRoundSQL, round.ProjectID, round.TaskID).Scan(&roundNumber)
	if errors.Is(err, pgx.ErrNoRows) {
		roundNumber = 1
	} else if err != nil {
		return nil, fmt.Errorf("loading latest review round: %w", err)
	} else {
		roundNumber++
	}
	round.RoundNumber = roundNumber
	created, err := scanRound(tx.QueryRow(ctx, createRoundSQL, round.ProjectID, round.TaskID, round.RoundNumber, round.RequestedBy,
		firstNonEmpty(round.TargetKind, ReviewTargetCodeDiff), jsonArray(round.CampaignChildren), jsonArray(round.CampaignRepositories),
		emptyToNil(round.Branch), emptyToNil(round.BaseBranch), jsonOrNil(round.TestsRun), emptyToNil(round.Notes),
		round.RequestedAt, round.CreatedAt, round.UpdatedAt))
	if err != nil {
		return nil, fmt.Errorf("creating review round: %w", err)
	}
	return created, nil
}

func (s *Store) ListRounds(ctx context.Context, projectID string, taskID int64) ([]*ReviewRound, error) {
	rows, err := s.pool.Query(ctx, listRoundsSQL, projectID, taskID)
	if err != nil {
		return nil, fmt.Errorf("listing review rounds: %w", err)
	}
	defer rows.Close()
	return scanRounds(rows)
}

func (s *Store) ListPipelineReviewStates(ctx context.Context, projectID string, taskIDs []int64) (map[int64]ReviewPipelineState, error) {
	states := make(map[int64]ReviewPipelineState, len(taskIDs))
	if len(taskIDs) == 0 {
		return states, nil
	}
	roundRows, err := s.pool.Query(ctx, listLatestPipelineRoundsSQL, projectID, taskIDs)
	if err != nil {
		return nil, fmt.Errorf("listing latest pipeline rounds: %w", err)
	}
	rounds, err := scanRounds(roundRows)
	roundRows.Close()
	if err != nil {
		return nil, fmt.Errorf("scanning latest pipeline rounds: %w", err)
	}
	for _, round := range rounds {
		state := states[round.TaskID]
		state.Round = round
		states[round.TaskID] = state
	}
	gateRows, err := s.pool.Query(ctx, listLatestPipelineGatesSQL, projectID, taskIDs)
	if err != nil {
		return nil, fmt.Errorf("listing latest pipeline gates: %w", err)
	}
	gates, err := scanGitHubCheckGates(gateRows)
	gateRows.Close()
	if err != nil {
		return nil, fmt.Errorf("scanning latest pipeline gates: %w", err)
	}
	for _, gate := range gates {
		state := states[gate.TaskID]
		state.Gate = gate
		states[gate.TaskID] = state
	}
	return states, nil
}

func (s *Store) GetRound(ctx context.Context, id int64) (*ReviewRound, error) {
	round, err := scanRound(s.pool.QueryRow(ctx, getRoundSQL, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound(fmt.Errorf("%w: %d", ErrMissingRound, id), "round_not_found")
	}
	if err != nil {
		return nil, fmt.Errorf("getting review round %d: %w", id, err)
	}
	return round, nil
}

func (s *Store) SetVerdict(ctx context.Context, id int64, verdict string, decidedBy string, notes string, decidedAt time.Time) (*ReviewRound, error) {
	round, err := scanRound(s.pool.QueryRow(ctx, setVerdictSQL, id, verdict, decidedBy, emptyToNil(notes), decidedAt, decidedAt))
	if errors.Is(err, pgx.ErrNoRows) {
		if existing, lookupErr := s.GetRound(ctx, id); lookupErr == nil && existing.Verdict == VerdictSuperseded {
			return nil, conflict(ErrStaleReviewRound, "stale_review_round")
		}
		return nil, notFound(fmt.Errorf("%w: %d", ErrMissingRound, id), "round_not_found")
	}
	if err != nil {
		return nil, fmt.Errorf("setting review verdict: %w", err)
	}
	return round, nil
}

func (s *Store) CreateFinding(ctx context.Context, finding *ReviewFinding) (*ReviewFinding, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("beginning create finding: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, lockReviewTaskSQL, finding.ProjectID, finding.TaskID); err != nil {
		return nil, fmt.Errorf("locking review task for finding creation: %w", err)
	}
	var verdict string
	if err := tx.QueryRow(ctx, `select coalesce(verdict, '') from den_review.review_rounds where id = $1`, finding.ReviewRoundID).Scan(&verdict); err != nil {
		return nil, fmt.Errorf("checking round before finding creation: %w", err)
	}
	if verdict == VerdictSuperseded {
		return nil, conflict(ErrStaleReviewRound, "stale_review_round")
	}
	var findingNumber int
	if err := tx.QueryRow(ctx, nextFindingNumberSQL, finding.ProjectID, finding.TaskID).Scan(&findingNumber); err != nil {
		return nil, fmt.Errorf("getting next finding number: %w", err)
	}
	finding.FindingNumber = findingNumber
	finding.FindingKey = fmt.Sprintf("R%d-%d", finding.TaskID, findingNumber)
	created, err := scanFinding(tx.QueryRow(ctx, createFindingSQL, finding.ProjectID, finding.FindingKey, finding.TaskID, finding.ReviewRoundID,
		finding.FindingNumber, finding.CreatedBy, finding.Category, finding.Summary, emptyToNil(finding.Notes),
		jsonOrNil(finding.FileReferences), jsonOrNil(finding.TestCommands), finding.Status, emptyToNil(finding.RunID),
		emptyToNil(finding.SubagentRole), finding.CreatedAt, finding.UpdatedAt))
	if err != nil {
		return nil, fmt.Errorf("creating review finding: %w", err)
	}
	if err := writeFindingEvent(ctx, tx, created, "finding_created", created.CreatedBy, "", created.Status, "", "", nil, created.RunID, created.SubagentRole, created.CreatedAt); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing review finding: %w", err)
	}
	return created, nil
}

func (s *Store) ListFindings(ctx context.Context, query ListFindingsQuery) ([]*ReviewFinding, error) {
	rows, err := s.pool.Query(ctx, listFindingsSQL, query.ProjectID, query.TaskID, query.ReviewRoundID, query.Statuses, query.Resolved)
	if err != nil {
		return nil, fmt.Errorf("listing review findings: %w", err)
	}
	defer rows.Close()
	return scanFindings(rows)
}

func (s *Store) GetFinding(ctx context.Context, id int64) (*ReviewFinding, error) {
	finding, err := scanFinding(s.pool.QueryRow(ctx, getFindingSQL, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound(fmt.Errorf("%w: %d", ErrMissingFinding, id), "finding_not_found")
	}
	if err != nil {
		return nil, fmt.Errorf("getting review finding %d: %w", id, err)
	}
	return finding, nil
}

func (s *Store) RespondToFinding(ctx context.Context, id int64, response FindingResponseUpdate, updatedAt time.Time) (*ReviewFinding, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("beginning finding response: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := getFindingTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	updated, err := scanFinding(tx.QueryRow(ctx, respondFindingSQL, id, response.RespondedBy, emptyToNil(response.ResponseNotes),
		emptyToNil(response.Status), emptyToNil(response.StatusNotes), response.FollowUpTaskID, emptyToNil(response.RunID), emptyToNil(response.SubagentRole), updatedAt))
	if err != nil {
		return nil, fmt.Errorf("responding to review finding: %w", err)
	}
	if err := writeFindingEvent(ctx, tx, updated, "implementer_response", response.RespondedBy, current.Status, updated.Status, response.StatusNotes, response.ResponseNotes, response.FollowUpTaskID, response.RunID, response.SubagentRole, updatedAt); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing finding response: %w", err)
	}
	return updated, nil
}

func (s *Store) SetFindingStatus(ctx context.Context, id int64, update FindingStatusUpdate, updatedAt time.Time) (*ReviewFinding, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("beginning finding status: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := getFindingTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	updated, err := scanFinding(tx.QueryRow(ctx, setFindingStatusSQL, id, update.Status, update.UpdatedBy, emptyToNil(update.Notes), update.FollowUpTaskID, emptyToNil(update.RunID), emptyToNil(update.SubagentRole), updatedAt))
	if err != nil {
		return nil, fmt.Errorf("setting review finding status: %w", err)
	}
	if err := writeFindingEvent(ctx, tx, updated, "status_changed", update.UpdatedBy, current.Status, updated.Status, update.Notes, "", update.FollowUpTaskID, update.RunID, update.SubagentRole, updatedAt); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing finding status: %w", err)
	}
	return updated, nil
}

func (s *Store) StorePacket(ctx context.Context, packet *ReviewPacket) (*ReviewPacket, error) {
	stored, err := storePacket(ctx, s.pool, packet)
	if err != nil {
		return nil, fmt.Errorf("storing review packet: %w", err)
	}
	return stored, nil
}

// storePacket inserts a packet, or updates the one that has the same
// idempotency key. A delivered packet is returned as it is, so a late
// reservation cannot undo its delivery.
func storePacket(ctx context.Context, db rowQuerier, packet *ReviewPacket) (*ReviewPacket, error) {
	stored, err := scanPacket(db.QueryRow(ctx, storePacketSQL, packet.ProjectID, packet.TaskID, packet.ReviewRoundID, packet.PacketKind,
		packet.Sender, packet.MessageID, jsonOrNil(packet.FrontMatter), jsonOrNil(packet.TypedEnvelope), packet.MarkdownBody,
		packet.SourceMarkdown, packet.ValidationStatus, jsonOrNil(packet.ValidationErrors), emptyToNil(packet.IdempotencyKey), packet.CreatedAt, packet.AcceptedAt))
	if errors.Is(err, pgx.ErrNoRows) {
		return scanPacket(db.QueryRow(ctx, getPacketByIdempotencySQL, packet.ProjectID, packet.IdempotencyKey))
	}
	return stored, err
}

func (s *Store) GetPacket(ctx context.Context, id int64) (*ReviewPacket, error) {
	packet, err := scanPacket(s.pool.QueryRow(ctx, getPacketSQL, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound(fmt.Errorf("review packet not found: %d", id), "packet_not_found")
	}
	if err != nil {
		return nil, fmt.Errorf("getting review packet %d: %w", id, err)
	}
	return packet, nil
}

func (s *Store) GetPacketByIdempotency(ctx context.Context, projectID string, idempotencyKey string) (*ReviewPacket, error) {
	if idempotencyKey == "" {
		return nil, nil
	}
	packet, err := scanPacket(s.pool.QueryRow(ctx, getPacketByIdempotencySQL, projectID, idempotencyKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting review packet by idempotency key: %w", err)
	}
	return packet, nil
}

func (s *Store) GetReviewFindingsPacketForRound(ctx context.Context, roundID int64) (*ReviewPacket, error) {
	packet, err := scanPacket(s.pool.QueryRow(ctx, getReviewFindingsPacketForRoundSQL, roundID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting review findings packet for round %d: %w", roundID, err)
	}
	return packet, nil
}

func (s *Store) GetFinalizationByRound(ctx context.Context, roundID int64) (*ReviewFinalization, error) {
	finalization, err := scanFinalization(s.pool.QueryRow(ctx, getFinalizationByRoundSQL, roundID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting review finalization for round %d: %w", roundID, err)
	}
	return finalization, nil
}

// BeginFinalization locks the review round and persists the verdict, packet
// identity, and saga row in one transaction. Remote message/task writes happen
// only after this transaction commits.
func (s *Store) BeginFinalization(
	ctx context.Context,
	finalization *ReviewFinalization,
	packet *ReviewPacket,
	mutation FinalizationMutation,
	decidedAt time.Time,
) (*ReviewFinalization, *ReviewPacket, *ReviewRound, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("beginning review finalization: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, lockReviewTaskSQL, finalization.ProjectID, finalization.TaskID); err != nil {
		return nil, nil, nil, fmt.Errorf("locking review task for finalization: %w", err)
	}

	round, err := scanRound(tx.QueryRow(ctx, getRoundForUpdateSQL, finalization.ReviewRoundID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil, notFound(fmt.Errorf("%w: %d", ErrMissingRound, finalization.ReviewRoundID), "round_not_found")
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("locking review round for finalization: %w", err)
	}
	existing, err := scanFinalization(tx.QueryRow(ctx, getFinalizationByRoundSQL, finalization.ReviewRoundID))
	if err == nil {
		if !finalizationMaterialsMatch(existing, finalization) {
			return nil, nil, nil, conflict(ErrFinalizationConflict, "review_finalization_conflict")
		}
		storedPacket, packetErr := scanPacket(tx.QueryRow(ctx, getPacketSQL, existing.PacketID))
		if packetErr != nil {
			return nil, nil, nil, fmt.Errorf("getting existing finalization packet: %w", packetErr)
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, nil, nil, fmt.Errorf("committing existing review finalization read: %w", err)
		}
		return existing, storedPacket, round, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil, fmt.Errorf("checking existing review finalization: %w", err)
	}
	currentRound, err := scanRound(tx.QueryRow(ctx, currentRoundForUpdateSQL, round.ProjectID, round.TaskID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil, fmt.Errorf("current review round disappeared while finalizing %d", round.ID)
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("loading current review round for finalization: %w", err)
	}
	if currentRound.ID != round.ID {
		return nil, nil, nil, conflict(fmt.Errorf("%w: round %d is superseded by current round %d", ErrStaleReviewRound, round.ID, currentRound.ID), "stale_review_round")
	}
	if round.Verdict != "" && (round.Verdict != finalization.Verdict ||
		round.VerdictBy != "" && round.VerdictBy != finalization.DecidedBy) {
		return nil, nil, nil, conflict(ErrFinalizationConflict, "review_finalization_conflict")
	}
	if err := s.applyFinalizationMutationTx(ctx, tx, round, finalization, mutation, decidedAt); err != nil {
		return nil, nil, nil, err
	}
	if len(mutation.PriorFindingResolutions) > 0 || len(mutation.NewFindings) > 0 {
		roundFindings, err := listFindingsTx(ctx, tx, round.ProjectID, round.TaskID, &round.ID)
		if err != nil {
			return nil, nil, nil, err
		}
		allFindings, err := listFindingsTx(ctx, tx, round.ProjectID, round.TaskID, nil)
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

	storedPacket, err := scanPacket(tx.QueryRow(ctx, getReviewFindingsPacketForRoundSQL, finalization.ReviewRoundID))
	if errors.Is(err, pgx.ErrNoRows) {
		packet.ValidationStatus = PacketStatusPendingMessageAppend
		storedPacket, err = storePacket(ctx, tx, packet)
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("reserving finalization packet: %w", err)
	}
	updatedRound, err := scanRound(tx.QueryRow(ctx, setVerdictSQL, round.ID, finalization.Verdict, finalization.DecidedBy,
		emptyToNil(finalization.Notes), decidedAt, decidedAt))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("persisting finalization verdict: %w", err)
	}

	finalization.PacketID = storedPacket.ID
	finalization.MaterialDigest = firstNonEmpty(finalization.MaterialDigest, finalization.IdempotencyKey)
	finalization.PacketIdempotencyKey = storedPacket.IdempotencyKey
	finalization.State = FinalizationStatePending
	if storedPacket.MessageID != nil {
		finalization.MessageID = storedPacket.MessageID
		finalization.PacketPostedAt = storedPacket.AcceptedAt
		if finalization.PacketPostedAt == nil {
			finalization.PacketPostedAt = &decidedAt
		}
		finalization.State = FinalizationStatePacketPosted
	}
	storedFinalization, err := scanFinalization(tx.QueryRow(ctx, insertFinalizationSQL,
		finalization.ProjectID, finalization.TaskID, finalization.ReviewRoundID, finalization.Verdict,
		finalization.DecidedBy, emptyToNil(finalization.Notes), finalization.ThreadID, emptyToNil(finalization.RunID),
		emptyToNil(finalization.SubagentRole), finalization.TargetTaskStatus, finalization.PacketID,
		finalization.IdempotencyKey, emptyToNil(finalization.MaterialDigest), finalization.PacketIdempotencyKey, finalization.State, finalization.MessageID,
		finalization.PacketPostedAt, finalization.CreatedAt, finalization.UpdatedAt))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("creating review finalization: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, nil, fmt.Errorf("committing review finalization: %w", err)
	}
	return storedFinalization, storedPacket, updatedRound, nil
}

func (s *Store) MarkFinalizationPacketPosted(
	ctx context.Context,
	id int64,
	messageID int64,
	postedAt time.Time,
) (*ReviewFinalization, *ReviewPacket, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("beginning finalization packet checkpoint: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := getFinalizationTx(ctx, tx, id)
	if err != nil {
		return nil, nil, err
	}
	packet, err := scanPacket(tx.QueryRow(ctx, acceptPacketSQL, current.PacketID, messageID, postedAt))
	if err != nil {
		return nil, nil, fmt.Errorf("accepting finalization packet: %w", err)
	}
	updated, err := scanFinalization(tx.QueryRow(ctx, markFinalizationPacketPostedSQL, id, messageID, postedAt))
	if err != nil {
		return nil, nil, fmt.Errorf("recording finalization packet checkpoint: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("committing finalization packet checkpoint: %w", err)
	}
	return updated, packet, nil
}

func (s *Store) MarkFinalizationTaskTransitioned(ctx context.Context, id int64, transitionedAt time.Time) (*ReviewFinalization, error) {
	finalization, err := scanFinalization(s.pool.QueryRow(ctx, markFinalizationTaskTransitionedSQL, id, transitionedAt))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound(fmt.Errorf("review finalization not found: %d", id), "review_finalization_not_found")
	}
	if err != nil {
		return nil, fmt.Errorf("recording finalization task checkpoint: %w", err)
	}
	return finalization, nil
}

func (s *Store) CompleteFinalization(ctx context.Context, id int64, completedAt time.Time) (*ReviewFinalization, error) {
	finalization, err := scanFinalization(s.pool.QueryRow(ctx, completeFinalizationSQL, id, completedAt))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, conflict(fmt.Errorf("review finalization %d is missing a delivery checkpoint", id), "review_finalization_incomplete")
	}
	if err != nil {
		return nil, fmt.Errorf("completing review finalization: %w", err)
	}
	return finalization, nil
}

func (s *Store) RecordFinalizationError(
	ctx context.Context,
	id int64,
	step string,
	message string,
	attemptedAt time.Time,
) (*ReviewFinalization, error) {
	finalization, err := scanFinalization(s.pool.QueryRow(ctx, recordFinalizationErrorSQL, id, step, message, attemptedAt))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound(fmt.Errorf("review finalization not found: %d", id), "review_finalization_not_found")
	}
	if err != nil {
		return nil, fmt.Errorf("recording review finalization error: %w", err)
	}
	return finalization, nil
}

func (s *Store) WorkflowSummary(ctx context.Context, projectID string, taskID int64) (WorkflowSummary, error) {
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

func (s *Store) RegisterGitHubCheckGate(ctx context.Context, gate *GitHubCheckGate, now time.Time) (*GitHubCheckGate, []*GitHubCheckGate, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("beginning github check gate registration: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, supersedeGitHubCheckGatesSQL, gate.ProjectID, gate.TaskID, gate.CommitSHA, now)
	if err != nil {
		return nil, nil, fmt.Errorf("superseding github check gates: %w", err)
	}
	superseded, err := scanGitHubCheckGates(rows)
	if err != nil {
		return nil, nil, err
	}
	stored, err := scanGitHubCheckGate(tx.QueryRow(ctx, upsertGitHubCheckGateSQL, gate.ProjectID, gate.TaskID, gate.Repository, gate.CommitSHA,
		gate.Ref, jsonOrNil(gate.RequiredChecks), gate.Status, gate.RequestedBy, emptyToNil(gate.AgentProfile),
		emptyToNil(gate.AgentInstanceID), emptyToNil(gate.SessionKey), gate.TimeoutAt, gate.PollIntervalSeconds,
		gate.NextPollAt, emptyToNil(gate.StatusURL), gate.CreatedAt, now))
	if err != nil {
		return nil, nil, fmt.Errorf("upserting github check gate: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("committing github check gate registration: %w", err)
	}
	return stored, superseded, nil
}

func (s *Store) GetGitHubCheckGate(ctx context.Context, projectID string, taskID int64, commitSHA string) (*GitHubCheckGate, error) {
	gate, err := scanGitHubCheckGate(s.pool.QueryRow(ctx, getGitHubCheckGateByCommitSQL, projectID, taskID, commitSHA))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound(fmt.Errorf("github check gate not found for task %d commit %s", taskID, commitSHA), "github_check_gate_not_found")
	}
	if err != nil {
		return nil, fmt.Errorf("getting github check gate by commit: %w", err)
	}
	return gate, nil
}

func (s *Store) ListGitHubCheckGateEvents(ctx context.Context, query ListGitHubCheckGateEventsQuery) ([]*GitHubCheckGateTerminalEvent, error) {
	rows, err := s.pool.Query(ctx, listGitHubCheckGateEventsSQL, query.ProjectID, query.TaskID, query.AfterID, query.Limit)
	if err != nil {
		return nil, fmt.Errorf("listing github check gate terminal events: %w", err)
	}
	defer rows.Close()
	events := make([]*GitHubCheckGateTerminalEvent, 0)
	for rows.Next() {
		event, scanErr := scanGitHubCheckGateEvent(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scanning github check gate terminal event: %w", scanErr)
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

func (s *Store) ListPendingGitHubCheckGates(ctx context.Context, now time.Time, limit int) ([]*GitHubCheckGate, error) {
	rows, err := s.pool.Query(ctx, listPendingGitHubCheckGatesSQL, now, limit)
	if err != nil {
		return nil, fmt.Errorf("listing pending github check gates: %w", err)
	}
	return scanGitHubCheckGates(rows)
}

func (s *Store) ListGitHubCheckGatesPendingEvidence(ctx context.Context, limit int) ([]*GitHubCheckGate, error) {
	rows, err := s.pool.Query(ctx, listGitHubCheckGatesPendingEvidenceSQL, limit)
	if err != nil {
		return nil, fmt.Errorf("listing github check gates pending evidence: %w", err)
	}
	return scanGitHubCheckGates(rows)
}

func (s *Store) CompleteGitHubCheckGate(ctx context.Context, id int64, status string, result GitHubCheckResult, checkedAt time.Time) (*GitHubCheckGate, bool, error) {
	nextPollAt := checkedAt
	if status == GitHubCheckGateStatusPending {
		current, err := s.getGitHubCheckGateByID(ctx, id)
		if err != nil {
			return nil, false, err
		}
		nextPollAt = checkedAt.Add(time.Duration(current.PollIntervalSeconds) * time.Second)
	}
	gate, err := scanGitHubCheckGate(s.pool.QueryRow(ctx, completeGitHubCheckGateSQL, id, status, emptyToNil(result.Summary),
		jsonArray(result.CheckRuns), emptyToNil(result.FailureSummary), emptyToNil(result.TerminalReason),
		jsonOrNil(result.MissingRequiredChecks), jsonOrNil(result.ObservedCheckRuns), checkedAt, nextPollAt))
	if errors.Is(err, pgx.ErrNoRows) {
		current, getErr := s.getGitHubCheckGateByID(ctx, id)
		if getErr != nil {
			return nil, false, getErr
		}
		return current, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("completing github check gate: %w", err)
	}
	return gate, true, nil
}

func (s *Store) ReopenGitHubCheckGate(ctx context.Context, req ReopenGitHubCheckGateRequest, now time.Time) (*GitHubCheckGate, bool, error) {
	gate, err := scanGitHubCheckGate(s.pool.QueryRow(ctx, reopenGitHubCheckGateSQL, req.ID, req.Attempt,
		jsonOrNil(req.RequiredChecks), req.Ref, req.TimeoutAt, req.PollIntervalSeconds, now))
	if errors.Is(err, pgx.ErrNoRows) {
		current, getErr := s.getGitHubCheckGateByID(ctx, req.ID)
		if getErr != nil {
			return nil, false, getErr
		}
		return current, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("reopening github check gate: %w", err)
	}
	return gate, true, nil
}

func (s *Store) DelayGitHubCheckGate(ctx context.Context, id int64, result GitHubCheckResult, nextPollAt time.Time, checkedAt time.Time) (*GitHubCheckGate, bool, error) {
	gate, err := scanGitHubCheckGate(s.pool.QueryRow(ctx, delayGitHubCheckGateSQL, id, emptyToNil(result.Summary),
		jsonArray(result.CheckRuns), emptyToNil(result.FailureSummary), emptyToNil(result.TerminalReason),
		jsonOrNil(result.MissingRequiredChecks), jsonOrNil(result.ObservedCheckRuns), checkedAt, nextPollAt))
	if errors.Is(err, pgx.ErrNoRows) {
		current, getErr := s.getGitHubCheckGateByID(ctx, id)
		if getErr != nil {
			return nil, false, getErr
		}
		return current, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("delaying github check gate: %w", err)
	}
	return gate, true, nil
}

func (s *Store) MarkGitHubCheckGateEvidencePosted(ctx context.Context, id int64, messageID int64, at time.Time) (*GitHubCheckGate, error) {
	gate, err := scanGitHubCheckGate(s.pool.QueryRow(ctx, markGitHubCheckGateEvidencePostedSQL, id, messageID, at))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound(fmt.Errorf("github check gate not found: %d", id), "github_check_gate_not_found")
	}
	if err != nil {
		return nil, fmt.Errorf("marking github check gate evidence posted: %w", err)
	}
	return gate, nil
}

func (s *Store) RecordGitHubCheckGateEvidenceError(ctx context.Context, id int64, messageError string, at time.Time) (*GitHubCheckGate, error) {
	gate, err := scanGitHubCheckGate(s.pool.QueryRow(ctx, recordGitHubCheckGateEvidenceErrorSQL, id, emptyToNil(messageError), at))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound(fmt.Errorf("github check gate not found: %d", id), "github_check_gate_not_found")
	}
	if err != nil {
		return nil, fmt.Errorf("recording github check gate evidence error: %w", err)
	}
	return gate, nil
}

func (s *Store) TimeoutGitHubCheckGate(ctx context.Context, id int64, checkedAt time.Time) (*GitHubCheckGate, bool, error) {
	current, err := s.getGitHubCheckGateByID(ctx, id)
	if err != nil {
		return nil, false, err
	}
	result := GitHubCheckResult{
		Status: GitHubCheckGateStatusTimedOut, Summary: "GitHub check gate timed out before all required checks passed.",
		TerminalReason: GitHubCheckTerminalReasonTimedOut, CheckRuns: current.CheckRuns,
		ObservedCheckRuns: current.ObservedCheckRuns, MissingRequiredChecks: current.MissingRequiredChecks,
	}
	return s.CompleteGitHubCheckGate(ctx, id, GitHubCheckGateStatusTimedOut, result, checkedAt)
}

func (s *Store) getGitHubCheckGateByID(ctx context.Context, id int64) (*GitHubCheckGate, error) {
	gate, err := scanGitHubCheckGate(s.pool.QueryRow(ctx, getGitHubCheckGateSQL, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound(fmt.Errorf("github check gate not found: %d", id), "github_check_gate_not_found")
	}
	if err != nil {
		return nil, fmt.Errorf("getting github check gate: %w", err)
	}
	return gate, nil
}

func writeFindingEvent(ctx context.Context, tx pgx.Tx, finding *ReviewFinding, kind string, actor string, oldStatus string, newStatus string, notes string, responseNotes string, followUpTaskID *int64, runID string, subagentRole string, createdAt time.Time) error {
	_, err := tx.Exec(ctx, insertFindingEventSQL, finding.ProjectID, finding.TaskID, finding.ReviewRoundID, finding.ID, kind, actor, emptyToNil(oldStatus), emptyToNil(newStatus), emptyToNil(notes), emptyToNil(responseNotes), followUpTaskID, emptyToNil(runID), emptyToNil(subagentRole), createdAt)
	if err != nil {
		return fmt.Errorf("writing finding event: %w", err)
	}
	return nil
}

func getFindingTx(ctx context.Context, tx pgx.Tx, id int64) (*ReviewFinding, error) {
	finding, err := scanFinding(tx.QueryRow(ctx, getFindingForUpdateSQL, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound(fmt.Errorf("%w: %d", ErrMissingFinding, id), "finding_not_found")
	}
	return finding, err
}

func (s *Store) applyFinalizationMutationTx(ctx context.Context, tx pgx.Tx, round *ReviewRound, finalization *ReviewFinalization, mutation FinalizationMutation, now time.Time) error {
	for _, resolution := range mutation.PriorFindingResolutions {
		current, err := getFindingTx(ctx, tx, resolution.FindingID)
		if err != nil {
			return err
		}
		if current.ProjectID != round.ProjectID || current.TaskID != round.TaskID {
			return notFound(fmt.Errorf("finding %d does not belong to this task", resolution.FindingID), "finding_not_found")
		}
		updated, err := scanFinding(tx.QueryRow(ctx, respondFindingSQL, resolution.FindingID, finalization.DecidedBy,
			emptyToNil(resolution.VerificationNote), resolution.Status, resolution.VerificationNote, nil,
			emptyToNil(finalization.RunID), emptyToNil(finalization.SubagentRole), now))
		if err != nil {
			return fmt.Errorf("applying finalization finding resolution %d: %w", resolution.FindingID, err)
		}
		if err := writeFindingEvent(ctx, tx, updated, "review_finalization_resolution", finalization.DecidedBy,
			current.Status, updated.Status, resolution.VerificationNote, resolution.VerificationNote, nil,
			finalization.RunID, finalization.SubagentRole, now); err != nil {
			return err
		}
	}
	for _, input := range mutation.NewFindings {
		var findingNumber int
		if err := tx.QueryRow(ctx, nextFindingNumberSQL, round.ProjectID, round.TaskID).Scan(&findingNumber); err != nil {
			return fmt.Errorf("getting next finalization finding number: %w", err)
		}
		findingKey := fmt.Sprintf("R%d-%d", round.TaskID, findingNumber)
		created, err := scanFinding(tx.QueryRow(ctx, createFindingSQL, round.ProjectID, findingKey, round.TaskID, round.ID,
			findingNumber, finalization.DecidedBy, input.Category, input.Summary, emptyToNil(input.Notes), jsonOrNil(input.FileReferences),
			jsonOrNil(input.TestCommands), StatusOpen, emptyToNil(finalization.RunID), emptyToNil(finalization.SubagentRole), now, now))
		if err != nil {
			return fmt.Errorf("creating finalization finding: %w", err)
		}
		if err := writeFindingEvent(ctx, tx, created, "review_finalization_finding_created", finalization.DecidedBy,
			"", created.Status, "", "", nil, finalization.RunID, finalization.SubagentRole, now); err != nil {
			return err
		}
	}
	return nil
}

func listFindingsTx(ctx context.Context, tx pgx.Tx, projectID string, taskID int64, roundID *int64) ([]*ReviewFinding, error) {
	rows, err := tx.Query(ctx, listFindingsSQL, projectID, taskID, roundID, []string(nil), (*bool)(nil))
	if err != nil {
		return nil, fmt.Errorf("listing finalization findings: %w", err)
	}
	defer rows.Close()
	findings, err := scanFindings(rows)
	if err != nil {
		return nil, fmt.Errorf("scanning finalization findings: %w", err)
	}
	return findings, nil
}

func buildWorkflowSummary(rounds []*ReviewRound, findings []*ReviewFinding) WorkflowSummary {
	var summary WorkflowSummary
	summary.ReviewRoundCount = len(rounds)
	if len(rounds) > 0 {
		summary.CurrentRound = rounds[len(rounds)-1]
		summary.CurrentVerdict = summary.CurrentRound.Verdict
	}
	byRound := map[int64][]*ReviewFinding{}
	for _, finding := range findings {
		byRound[finding.ReviewRoundID] = append(byRound[finding.ReviewRoundID], finding)
		if resolvedStatus(finding.Status) {
			summary.ResolvedFindingCount++
			summary.ResolvedFindings = append(summary.ResolvedFindings, finding)
		} else {
			summary.UnresolvedFindingCount++
			summary.OpenFindings = append(summary.OpenFindings, finding)
		}
		if finding.Status == StatusClaimedFixed || resolvedStatus(finding.Status) {
			summary.AddressedFindingCount++
		}
	}
	for _, round := range rounds {
		entry := ReviewTimelineEntry{
			ReviewRoundID: round.ID, RoundNumber: round.RoundNumber, TargetKind: firstNonEmpty(round.TargetKind, ReviewTargetCodeDiff),
			CampaignChildren: round.CampaignChildren, CampaignRepositories: round.CampaignRepositories,
			Branch: round.Branch, RequestedBy: round.RequestedBy, RequestedAt: round.RequestedAt,
			Verdict: round.Verdict, VerdictBy: round.VerdictBy, VerdictAt: round.VerdictAt,
		}
		for _, finding := range byRound[round.ID] {
			entry.TotalFindings++
			if resolvedStatus(finding.Status) {
				entry.ResolvedFindings++
				entry.AddressedFindings++
			} else {
				entry.OpenFindings++
			}
			if finding.Status == StatusClaimedFixed {
				entry.ClaimedFixedFindings++
				entry.AddressedFindings++
			}
		}
		summary.Timeline = append(summary.Timeline, entry)
	}
	return summary
}

func scanRounds(rows pgx.Rows) ([]*ReviewRound, error) {
	var rounds []*ReviewRound
	for rows.Next() {
		round, err := scanRound(rows)
		if err != nil {
			return nil, err
		}
		rounds = append(rounds, round)
	}
	return rounds, rows.Err()
}

func scanFindings(rows pgx.Rows) ([]*ReviewFinding, error) {
	var findings []*ReviewFinding
	for rows.Next() {
		finding, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		findings = append(findings, finding)
	}
	return findings, rows.Err()
}

func scanGitHubCheckGates(rows pgx.Rows) ([]*GitHubCheckGate, error) {
	defer rows.Close()
	var gates []*GitHubCheckGate
	for rows.Next() {
		gate, err := scanGitHubCheckGate(rows)
		if err != nil {
			return nil, err
		}
		gates = append(gates, gate)
	}
	return gates, rows.Err()
}

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRound(row rowScanner) (*ReviewRound, error) {
	var round ReviewRound
	var tests []byte
	var campaignChildren []byte
	var campaignRepositories []byte
	err := row.Scan(&round.ID, &round.ProjectID, &round.TaskID, &round.RoundNumber, &round.RequestedBy, &round.TargetKind,
		&campaignChildren, &campaignRepositories, &round.Branch, &round.BaseBranch, &tests, &round.Notes,
		&round.Verdict, &round.VerdictBy,
		&round.VerdictNotes, &round.RequestedAt, &round.VerdictAt, &round.CreatedAt, &round.UpdatedAt)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(tests, &round.TestsRun)
	_ = json.Unmarshal(campaignChildren, &round.CampaignChildren)
	_ = json.Unmarshal(campaignRepositories, &round.CampaignRepositories)
	return &round, nil
}

func scanFinding(row rowScanner) (*ReviewFinding, error) {
	var finding ReviewFinding
	var fileRefs []byte
	var testCommands []byte
	err := row.Scan(&finding.ID, &finding.ProjectID, &finding.FindingKey, &finding.TaskID, &finding.ReviewRoundID, &finding.RoundNumber,
		&finding.FindingNumber, &finding.CreatedBy, &finding.Category, &finding.Summary, &finding.Notes, &fileRefs, &testCommands,
		&finding.Status, &finding.StatusUpdatedBy, &finding.StatusNotes, &finding.StatusUpdatedAt, &finding.ResponseBy,
		&finding.ResponseNotes, &finding.ResponseAt, &finding.FollowUpTaskID, &finding.RunID, &finding.SubagentRole,
		&finding.CreatedAt, &finding.UpdatedAt)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(fileRefs, &finding.FileReferences)
	_ = json.Unmarshal(testCommands, &finding.TestCommands)
	return &finding, nil
}

func scanPacket(row rowScanner) (*ReviewPacket, error) {
	var packet ReviewPacket
	var frontMatter []byte
	var typedEnvelope []byte
	var validationErrors []byte
	err := row.Scan(&packet.ID, &packet.ProjectID, &packet.TaskID, &packet.ReviewRoundID, &packet.PacketKind, &packet.Sender, &packet.MessageID,
		&frontMatter, &typedEnvelope, &packet.MarkdownBody, &packet.SourceMarkdown, &packet.ValidationStatus, &validationErrors,
		&packet.IdempotencyKey, &packet.CreatedAt, &packet.AcceptedAt)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(frontMatter, &packet.FrontMatter)
	_ = json.Unmarshal(typedEnvelope, &packet.TypedEnvelope)
	_ = json.Unmarshal(validationErrors, &packet.ValidationErrors)
	return &packet, nil
}

func scanFinalization(row rowScanner) (*ReviewFinalization, error) {
	var finalization ReviewFinalization
	err := row.Scan(
		&finalization.ID, &finalization.ProjectID, &finalization.TaskID, &finalization.ReviewRoundID,
		&finalization.Verdict, &finalization.DecidedBy, &finalization.Notes, &finalization.ThreadID,
		&finalization.RunID, &finalization.SubagentRole, &finalization.TargetTaskStatus,
		&finalization.PacketID, &finalization.IdempotencyKey, &finalization.MaterialDigest, &finalization.PacketIdempotencyKey,
		&finalization.State, &finalization.MessageID, &finalization.PacketPostedAt,
		&finalization.TaskTransitionedAt, &finalization.CompletedAt, &finalization.LastErrorStep,
		&finalization.LastError, &finalization.MessageAttempts, &finalization.TaskTransitionAttempts,
		&finalization.CreatedAt, &finalization.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &finalization, nil
}

func getFinalizationTx(ctx context.Context, tx pgx.Tx, id int64) (*ReviewFinalization, error) {
	finalization, err := scanFinalization(tx.QueryRow(ctx, getFinalizationForUpdateSQL, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound(fmt.Errorf("review finalization not found: %d", id), "review_finalization_not_found")
	}
	if err != nil {
		return nil, fmt.Errorf("getting review finalization %d: %w", id, err)
	}
	return finalization, nil
}

func scanGitHubCheckGate(row rowScanner) (*GitHubCheckGate, error) {
	var gate GitHubCheckGate
	var requiredChecks []byte
	var checkRuns []byte
	var missingRequiredChecks []byte
	var observedCheckRuns []byte
	err := row.Scan(&gate.ID, &gate.ProjectID, &gate.TaskID, &gate.Repository, &gate.CommitSHA, &gate.Ref,
		&requiredChecks, &gate.Status, &gate.RequestedBy, &gate.AgentProfile, &gate.AgentInstanceID,
		&gate.SessionKey, &gate.TimeoutAt, &gate.PollIntervalSeconds, &gate.NextPollAt, &gate.LastCheckedAt,
		&gate.CompletedAt, &gate.StatusURL, &gate.Summary, &checkRuns, &gate.FailureSummary, &gate.TerminalReason,
		&missingRequiredChecks, &observedCheckRuns, &gate.EvidenceMessageStatus,
		&gate.EvidenceMessageID, &gate.EvidenceMessageError, &gate.EvidenceMessageAttemptedAt, &gate.CreatedAt, &gate.UpdatedAt,
		&gate.Attempt)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(requiredChecks, &gate.RequiredChecks)
	_ = json.Unmarshal(checkRuns, &gate.CheckRuns)
	_ = json.Unmarshal(missingRequiredChecks, &gate.MissingRequiredChecks)
	_ = json.Unmarshal(observedCheckRuns, &gate.ObservedCheckRuns)
	return &gate, nil
}

func scanGitHubCheckGateEvent(row rowScanner) (*GitHubCheckGateTerminalEvent, error) {
	var event GitHubCheckGateTerminalEvent
	var requiredChecks, checkRuns, observedCheckRuns, missingRequiredChecks []byte
	err := row.Scan(&event.ID, &event.Schema, &event.SchemaVersion, &event.GateID, &event.ProjectID, &event.TaskID,
		&event.Repository, &event.CommitSHA, &event.Ref, &event.Status, &event.TerminalReason,
		&requiredChecks, &checkRuns, &observedCheckRuns, &missingRequiredChecks, &event.Summary, &event.FailureSummary,
		&event.RequestedBy, &event.AgentProfile, &event.AgentInstanceID, &event.SessionKey,
		&event.GateCreatedAt, &event.CompletedAt, &event.CreatedAt, &event.Attempt)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(requiredChecks, &event.RequiredChecks)
	_ = json.Unmarshal(checkRuns, &event.CheckRuns)
	_ = json.Unmarshal(observedCheckRuns, &event.ObservedCheckRuns)
	_ = json.Unmarshal(missingRequiredChecks, &event.MissingRequiredChecks)
	return &event, nil
}

func jsonOrNil(value any) any {
	if value == nil {
		return nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	if string(data) == "null" || string(data) == "[]" {
		return nil
	}
	return data
}

// jsonArray normalizes slice-backed JSON fields that cross the durable gate
// boundary. Terminal event arrays are not nullable, and an empty observation
// is a meaningful fact rather than missing data.
func jsonArray(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil || string(data) == "null" {
		return []byte("[]")
	}
	return data
}

func emptyToNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}

const (
	roundColumns                = `id, project_id, task_id, round_number, requested_by, coalesce(target_kind, 'code_diff'), coalesce(campaign_children, '[]'::jsonb), coalesce(campaign_repositories, '[]'::jsonb), coalesce(branch, ''), coalesce(base_branch, ''), coalesce(tests_run, '[]'::jsonb), coalesce(notes, ''), coalesce(verdict, ''), coalesce(verdict_by, ''), coalesce(verdict_notes, ''), requested_at, verdict_at, created_at, updated_at`
	findingColumns              = `f.id, f.project_id, f.finding_key, f.task_id, f.review_round_id, r.round_number, f.finding_number, f.created_by, f.category, f.summary, coalesce(f.notes, ''), coalesce(f.file_references, '[]'::jsonb), coalesce(f.test_commands, '[]'::jsonb), f.status, coalesce(f.status_updated_by, ''), coalesce(f.status_notes, ''), f.status_updated_at, coalesce(f.response_by, ''), coalesce(f.response_notes, ''), f.response_at, f.follow_up_task_id, coalesce(f.run_id, ''), coalesce(f.subagent_role, ''), f.created_at, f.updated_at`
	packetColumns               = `id, project_id, task_id, review_round_id, packet_kind, sender, message_id, front_matter, typed_envelope, markdown_body, source_markdown, validation_status, coalesce(validation_errors, '[]'::jsonb), coalesce(idempotency_key, ''), created_at, accepted_at`
	finalizationColumns         = `id, project_id, task_id, review_round_id, verdict, decided_by, coalesce(notes, ''), thread_id, coalesce(run_id, ''), coalesce(subagent_role, ''), target_task_status, packet_id, idempotency_key, coalesce(material_digest, ''), packet_idempotency_key, state, message_id, packet_posted_at, task_transitioned_at, completed_at, coalesce(last_error_step, ''), coalesce(last_error, ''), message_attempts, task_transition_attempts, created_at, updated_at`
	githubCheckGateColumns      = `id, project_id, task_id, repository, commit_sha, ref, coalesce(required_checks, '[]'::jsonb), status, requested_by, coalesce(agent_profile, ''), coalesce(agent_instance_id, ''), coalesce(session_key, ''), timeout_at, poll_interval_seconds, next_poll_at, last_checked_at, completed_at, coalesce(status_url, ''), coalesce(summary, ''), coalesce(check_runs, '[]'::jsonb), coalesce(failure_summary, ''), coalesce(terminal_reason, ''), coalesce(missing_required_checks, '[]'::jsonb), coalesce(observed_check_runs, '[]'::jsonb), evidence_message_status, evidence_message_id, coalesce(evidence_message_error, ''), evidence_message_attempted_at, created_at, updated_at, attempt`
	githubCheckGateEventColumns = `id, schema, schema_version, gate_id, project_id, task_id, repository, commit_sha, ref, status, terminal_reason, required_checks, check_runs, observed_check_runs, missing_required_checks, coalesce(summary, ''), coalesce(failure_summary, ''), requested_by, coalesce(agent_profile, ''), coalesce(agent_instance_id, ''), coalesce(session_key, ''), gate_created_at, completed_at, created_at, attempt`
)

const (
	latestRoundSQL              = `select round_number from den_review.review_rounds where project_id = $1 and task_id = $2 order by round_number desc limit 1`
	createRoundSQL              = `insert into den_review.review_rounds(project_id, task_id, round_number, requested_by, target_kind, campaign_children, campaign_repositories, branch, base_branch, tests_run, notes, requested_at, created_at, updated_at) values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) returning ` + roundColumns
	listRoundsSQL               = `select ` + roundColumns + ` from den_review.review_rounds where project_id = $1 and task_id = $2 order by round_number asc`
	listLatestPipelineRoundsSQL = `select distinct on (task_id) ` + roundColumns + ` from den_review.review_rounds where project_id = $1 and task_id = any($2::bigint[]) order by task_id, round_number desc, id desc`
	getRoundSQL                 = `select ` + roundColumns + ` from den_review.review_rounds where id = $1`
	getRoundForUpdateSQL        = `select ` + roundColumns + ` from den_review.review_rounds where id = $1 for update`
	currentRoundForUpdateSQL    = `select ` + roundColumns + ` from den_review.review_rounds where project_id = $1 and task_id = $2 order by round_number desc, id desc limit 1 for update`
	lockReviewTaskSQL           = `select pg_advisory_xact_lock(hashtextextended($1 || ':' || ($2::bigint)::text, 0))`
	setVerdictSQL               = `update den_review.review_rounds set verdict = $2, verdict_by = $3, verdict_notes = $4, verdict_at = $5, updated_at = $6 where id = $1 and coalesce(verdict, '') <> 'superseded' returning ` + roundColumns
	nextFindingNumberSQL        = `select coalesce(max(finding_number), 0) + 1 from den_review.review_findings where project_id = $1 and task_id = $2`
	createFindingSQL            = `
with inserted as (
	insert into den_review.review_findings(project_id, finding_key, task_id, review_round_id, finding_number, created_by, category, summary, notes, file_references, test_commands, status, run_id, subagent_role, created_at, updated_at)
	values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
	returning *
)
select ` + findingColumns + `
from inserted f
join den_review.review_rounds r on r.id = f.review_round_id`
)

const (
	listFindingsSQL        = `select ` + findingColumns + ` from den_review.review_findings f join den_review.review_rounds r on r.id = f.review_round_id where f.project_id = $1 and f.task_id = $2 and ($3::bigint is null or f.review_round_id = $3) and (coalesce(cardinality($4::text[]), 0) = 0 or f.status = any($4)) and ($5::bool is null or ($5 = true and f.status in ('verified_fixed','superseded','split_to_follow_up')) or ($5 = false and f.status not in ('verified_fixed','superseded','split_to_follow_up'))) order by f.finding_number asc`
	getFindingSQL          = `select ` + findingColumns + ` from den_review.review_findings f join den_review.review_rounds r on r.id = f.review_round_id where f.id = $1`
	getFindingForUpdateSQL = `select ` + findingColumns + ` from den_review.review_findings f join den_review.review_rounds r on r.id = f.review_round_id where f.id = $1 for update`
	respondFindingSQL      = `
with updated as (
	update den_review.review_findings
	set response_by = $2,
	    response_notes = $3,
	    response_at = $9,
	    status = coalesce($4, status),
	    status_updated_by = case when $4::text is null then status_updated_by else $2 end,
	    status_notes = case when $4::text is null then status_notes else $5 end,
	    status_updated_at = case when $4::text is null then status_updated_at else $9 end,
	    follow_up_task_id = case when $4 = 'split_to_follow_up' then $6::bigint when $4::text is null then follow_up_task_id else null::bigint end,
	    run_id = coalesce($7, run_id),
	    subagent_role = coalesce($8, subagent_role),
	    updated_at = $9
	where id = $1
	returning *
)
select ` + findingColumns + `
from updated f
join den_review.review_rounds r on r.id = f.review_round_id`
)

const setFindingStatusSQL = `
with updated as (
	update den_review.review_findings
	set status = $2,
	    status_updated_by = $3,
	    status_notes = $4,
	    status_updated_at = $8,
	    follow_up_task_id = case when $2 = 'split_to_follow_up' then $5::bigint else null::bigint end,
	    run_id = coalesce($6, run_id),
	    subagent_role = coalesce($7, subagent_role),
	    updated_at = $8
	where id = $1
	returning *
)
select ` + findingColumns + `
from updated f
join den_review.review_rounds r on r.id = f.review_round_id`

const (
	insertFindingEventSQL              = `insert into den_review.review_finding_events(project_id, task_id, review_round_id, review_finding_id, event_kind, actor, old_status, new_status, notes, response_notes, follow_up_task_id, run_id, subagent_role, created_at) values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`
	storePacketSQL                     = `insert into den_review.review_packets(project_id, task_id, review_round_id, packet_kind, sender, message_id, front_matter, typed_envelope, markdown_body, source_markdown, validation_status, validation_errors, idempotency_key, created_at, accepted_at) values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) on conflict(project_id, idempotency_key) do update set message_id = excluded.message_id, front_matter = excluded.front_matter, typed_envelope = excluded.typed_envelope, markdown_body = excluded.markdown_body, source_markdown = excluded.source_markdown, validation_status = excluded.validation_status, validation_errors = excluded.validation_errors, accepted_at = excluded.accepted_at where review_packets.validation_status <> 'accepted' or review_packets.message_id is null returning ` + packetColumns
	getPacketSQL                       = `select ` + packetColumns + ` from den_review.review_packets where id = $1`
	getPacketByIdempotencySQL          = `select ` + packetColumns + ` from den_review.review_packets where project_id = $1 and idempotency_key = $2`
	getReviewFindingsPacketForRoundSQL = `select ` + packetColumns + ` from den_review.review_packets where review_round_id = $1 and packet_kind = 'review_findings' order by (message_id is not null) desc, accepted_at desc nulls last, id desc limit 1`
	acceptPacketSQL                    = `update den_review.review_packets set message_id = coalesce(message_id, $2), validation_status = 'accepted', accepted_at = coalesce(accepted_at, $3) where id = $1 returning ` + packetColumns
)

const (
	getFinalizationByRoundSQL   = `select ` + finalizationColumns + ` from den_review.review_finalizations where review_round_id = $1`
	getFinalizationForUpdateSQL = `select ` + finalizationColumns + ` from den_review.review_finalizations where id = $1 for update`
	insertFinalizationSQL       = `
insert into den_review.review_finalizations(
	project_id, task_id, review_round_id, verdict, decided_by, notes, thread_id, run_id, subagent_role,
	target_task_status, packet_id, idempotency_key, material_digest, packet_idempotency_key, state, message_id,
	packet_posted_at, created_at, updated_at)
values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
returning ` + finalizationColumns
	markFinalizationPacketPostedSQL = `
update den_review.review_finalizations
set state = case when state = 'complete' then state else 'packet_posted' end,
	message_id = coalesce(message_id, $2),
	packet_posted_at = coalesce(packet_posted_at, $3),
	last_error_step = null,
	last_error = null,
	message_attempts = greatest(message_attempts, 1),
	updated_at = $3
where id = $1
returning ` + finalizationColumns
	markFinalizationTaskTransitionedSQL = `
update den_review.review_finalizations
set state = case when state = 'complete' then state else 'task_transitioned' end,
	task_transitioned_at = coalesce(task_transitioned_at, $2),
	last_error_step = null,
	last_error = null,
	task_transition_attempts = greatest(task_transition_attempts, 1),
	updated_at = $2
where id = $1
returning ` + finalizationColumns
	completeFinalizationSQL = `
update den_review.review_finalizations
set state = 'complete',
	completed_at = coalesce(completed_at, $2),
	last_error_step = null,
	last_error = null,
	updated_at = $2
where id = $1
  and packet_posted_at is not null
  and task_transitioned_at is not null
returning ` + finalizationColumns
	recordFinalizationErrorSQL = `
update den_review.review_finalizations
set state = case
		when state = 'complete'
			or ($2 = 'packet_delivery' and packet_posted_at is not null)
			or ($2 = 'task_transition' and task_transitioned_at is not null)
			or ($2 = 'completion' and completed_at is not null)
		then state
		else 'retryable_error'
	end,
	last_error_step = case
		when state = 'complete'
			or ($2 = 'packet_delivery' and packet_posted_at is not null)
			or ($2 = 'task_transition' and task_transitioned_at is not null)
			or ($2 = 'completion' and completed_at is not null)
		then last_error_step
		else $2
	end,
	last_error = case
		when state = 'complete'
			or ($2 = 'packet_delivery' and packet_posted_at is not null)
			or ($2 = 'task_transition' and task_transitioned_at is not null)
			or ($2 = 'completion' and completed_at is not null)
		then last_error
		else $3
	end,
	message_attempts = case when $2 = 'packet_delivery' then greatest(message_attempts, 1) else message_attempts end,
	task_transition_attempts = case when $2 = 'task_transition' then greatest(task_transition_attempts, 1) else task_transition_attempts end,
	updated_at = $4
where id = $1
returning ` + finalizationColumns
)

const (
	supersedeGitHubCheckGatesSQL = `
with updated as (
	update den_review.github_check_gates
	set status = 'superseded',
	    completed_at = $4,
	    summary = 'Superseded by newer commit ' || $3,
	    terminal_reason = 'superseded',
	    evidence_message_status = 'pending',
	    evidence_message_error = null,
	    updated_at = $4
	where project_id = $1
	  and task_id = $2
	  and commit_sha <> $3
	  and status = 'pending'
	returning *
), inserted_events as (
	insert into den_review.github_check_gate_terminal_events(
		gate_id, project_id, task_id, repository, commit_sha, ref, status, terminal_reason,
		required_checks, check_runs, observed_check_runs, missing_required_checks, summary, failure_summary,
		requested_by, agent_profile, agent_instance_id, session_key, gate_created_at, completed_at, created_at, attempt)
	select id, project_id, task_id, repository, commit_sha, ref, status, terminal_reason,
		required_checks, coalesce(check_runs, '[]'::jsonb), observed_check_runs, missing_required_checks, summary, failure_summary,
		requested_by, agent_profile, agent_instance_id, session_key, created_at, completed_at, $4, attempt
	from updated
	on conflict(gate_id, attempt) do nothing
)
select ` + githubCheckGateColumns + ` from updated`
	upsertGitHubCheckGateSQL = `
insert into den_review.github_check_gates(project_id, task_id, repository, commit_sha, ref, required_checks, status, requested_by, agent_profile, agent_instance_id, session_key, timeout_at, poll_interval_seconds, next_poll_at, status_url, created_at, updated_at)
values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
on conflict(project_id, task_id, commit_sha) do update
set repository = excluded.repository,
    ref = case when den_review.github_check_gates.status = 'pending' then excluded.ref else den_review.github_check_gates.ref end,
    required_checks = case when den_review.github_check_gates.status = 'pending' then excluded.required_checks else den_review.github_check_gates.required_checks end,
    requested_by = excluded.requested_by,
    agent_profile = excluded.agent_profile,
    agent_instance_id = excluded.agent_instance_id,
    session_key = excluded.session_key,
    timeout_at = den_review.github_check_gates.timeout_at,
    poll_interval_seconds = case when den_review.github_check_gates.status = 'pending' then excluded.poll_interval_seconds else den_review.github_check_gates.poll_interval_seconds end,
    next_poll_at = case when den_review.github_check_gates.status = 'pending' then excluded.next_poll_at else den_review.github_check_gates.next_poll_at end,
    status_url = excluded.status_url,
    updated_at = excluded.updated_at
returning ` + githubCheckGateColumns
	listPendingGitHubCheckGatesSQL         = `select ` + githubCheckGateColumns + ` from den_review.github_check_gates where status = 'pending' and next_poll_at <= $1 order by next_poll_at asc, id asc limit $2`
	listGitHubCheckGatesPendingEvidenceSQL = `select ` + githubCheckGateColumns + ` from den_review.github_check_gates where evidence_message_status in ('pending','error') and status in ('passed','failed','timed_out','superseded') order by coalesce(evidence_message_attempted_at, completed_at, updated_at), id limit $1`
	getGitHubCheckGateSQL                  = `select ` + githubCheckGateColumns + ` from den_review.github_check_gates where id = $1`
	getGitHubCheckGateByCommitSQL          = `select ` + githubCheckGateColumns + ` from den_review.github_check_gates where project_id = $1 and task_id = $2 and commit_sha = $3`
	listLatestPipelineGatesSQL             = `select distinct on (task_id) ` + githubCheckGateColumns + ` from den_review.github_check_gates where project_id = $1 and task_id = any($2::bigint[]) order by task_id, created_at desc, id desc`
	listGitHubCheckGateEventsSQL           = `select ` + githubCheckGateEventColumns + ` from den_review.github_check_gate_terminal_events where project_id = $1 and ($2::bigint = 0 or task_id = $2) and id > $3 order by id limit $4`
	completeGitHubCheckGateSQL             = `
with updated as (
update den_review.github_check_gates
set status = $2,
    summary = $3,
    check_runs = $4,
    failure_summary = $5,
    terminal_reason = $6,
    missing_required_checks = coalesce($7, '[]'::jsonb),
    observed_check_runs = coalesce($8, '[]'::jsonb),
    last_checked_at = $9,
    completed_at = case when $2 in ('passed','failed','timed_out','superseded') then $9 else completed_at end,
    next_poll_at = $10,
    evidence_message_status = case when $2 in ('passed','failed','timed_out','superseded') then 'pending' else evidence_message_status end,
    evidence_message_error = case when $2 in ('passed','failed','timed_out','superseded') then null else evidence_message_error end,
    updated_at = $9
where id = $1
  and status = 'pending'
returning *
), inserted_event as (
	insert into den_review.github_check_gate_terminal_events(
		gate_id, project_id, task_id, repository, commit_sha, ref, status, terminal_reason,
		required_checks, check_runs, observed_check_runs, missing_required_checks, summary, failure_summary,
		requested_by, agent_profile, agent_instance_id, session_key, gate_created_at, completed_at, created_at, attempt)
	select id, project_id, task_id, repository, commit_sha, ref, status, terminal_reason,
		required_checks, coalesce(check_runs, '[]'::jsonb), observed_check_runs, missing_required_checks, summary, failure_summary,
		requested_by, agent_profile, agent_instance_id, session_key, created_at, completed_at, $9, attempt
	from updated where status in ('passed','failed','timed_out','superseded')
	on conflict(gate_id, attempt) do nothing
)
select ` + githubCheckGateColumns + ` from updated`
	reopenGitHubCheckGateSQL = `
update den_review.github_check_gates
set status = 'pending',
    attempt = attempt + 1,
    required_checks = $3,
    ref = $4,
    timeout_at = $5,
    poll_interval_seconds = $6,
    next_poll_at = $7,
    completed_at = null,
    terminal_reason = null,
    failure_summary = null,
    summary = 'Re-evaluating after re-registration.',
    evidence_message_status = 'not_required',
    evidence_message_id = null,
    evidence_message_error = null,
    evidence_message_attempted_at = null,
    updated_at = $7
where id = $1
  and attempt = $2
  and status in ('failed','timed_out')
returning ` + githubCheckGateColumns
	delayGitHubCheckGateSQL = `
update den_review.github_check_gates
set summary = $2,
    check_runs = $3,
    failure_summary = $4,
    terminal_reason = $5,
    missing_required_checks = coalesce($6, '[]'::jsonb),
    observed_check_runs = coalesce($7, '[]'::jsonb),
    last_checked_at = $8,
    next_poll_at = $9,
    updated_at = $8
where id = $1
  and status = 'pending'
returning ` + githubCheckGateColumns
	markGitHubCheckGateEvidencePostedSQL = `
update den_review.github_check_gates
set evidence_message_status = 'posted',
    evidence_message_id = $2,
    evidence_message_error = null,
    evidence_message_attempted_at = $3,
    updated_at = $3
where id = $1
returning ` + githubCheckGateColumns
	recordGitHubCheckGateEvidenceErrorSQL = `
update den_review.github_check_gates
set evidence_message_status = 'error',
    evidence_message_error = $2,
    evidence_message_attempted_at = $3,
    updated_at = $3
where id = $1
returning ` + githubCheckGateColumns
)
