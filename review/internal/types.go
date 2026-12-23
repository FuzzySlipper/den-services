package review

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	VerdictChangesRequested    = "changes_requested"
	VerdictLooksGood           = "looks_good"
	VerdictFollowUpNeeded      = "follow_up_needed"
	VerdictBlockedByDependency = "blocked_by_dependency"
	VerdictSuperseded          = "superseded"

	CategoryBlockingBug       = "blocking_bug"
	CategoryAcceptanceGap     = "acceptance_gap"
	CategoryTestWeakness      = "test_weakness"
	CategoryFollowUpCandidate = "follow_up_candidate"

	StatusOpen            = "open"
	StatusClaimedFixed    = "claimed_fixed"
	StatusVerifiedFixed   = "verified_fixed"
	StatusNotFixed        = "not_fixed"
	StatusSuperseded      = "superseded"
	StatusSplitToFollowUp = "split_to_follow_up"

	PacketSchema                  = "den_review_packet"
	ReviewCompletionReceiptSchema = "den_review.completion_receipt.v1"
	PacketKindReviewRequest       = "review_request"
	PacketKindRereviewRequest     = "rereview_request"
	PacketKindReviewFindings      = "review_findings"
	PacketKindResponse            = "implementer_response"
	PacketKindCompletion          = "completion_evidence"

	PacketStatusValid                = "valid"
	PacketStatusAccepted             = "accepted"
	PacketStatusPendingMessageAppend = "pending_message_append"

	FinalizationStatePending          = "pending"
	FinalizationStatePacketPosted     = "packet_posted"
	FinalizationStateTaskTransitioned = "task_transitioned"
	FinalizationStateComplete         = "complete"
	FinalizationStateRetryableError   = "retryable_error"

	FinalizationStepPacketDelivery = "packet_delivery"
	FinalizationStepTaskTransition = "task_transition"
	FinalizationStepCompletion     = "completion"

	GitHubCheckGateStatusPending    = "pending"
	GitHubCheckGateStatusPassed     = "passed"
	GitHubCheckGateStatusFailed     = "failed"
	GitHubCheckGateStatusTimedOut   = "timed_out"
	GitHubCheckGateStatusSuperseded = "superseded"

	GitHubCheckTerminalReasonChecksPassed          = "checks_passed"
	GitHubCheckTerminalReasonChecksFailed          = "checks_failed"
	GitHubCheckTerminalReasonRequiredChecksMissing = "required_checks_missing"
	GitHubCheckTerminalReasonTimedOut              = "timeout"
	GitHubCheckTerminalReasonSuperseded            = "superseded"

	GitHubCheckGateTerminalEventSchema        = "den_review.github_check_gate_terminal_event"
	GitHubCheckGateTerminalEventSchemaVersion = 1

	GitHubCheckEvidenceStatusNotRequired = "not_required"
	GitHubCheckEvidenceStatusPending     = "pending"
	GitHubCheckEvidenceStatusPosted      = "posted"
	GitHubCheckEvidenceStatusError       = "error"

	GitHubCheckDiscoveryNotValidated = "not_validated"
	GitHubCheckDiscoveryValid        = "valid"
	GitHubCheckDiscoveryMissing      = "missing_required_checks"

	TaskStatusInProgress = "in_progress"
	TaskStatusReview     = "review"
	TaskStatusDone       = "done"
	TaskStatusCancelled  = "cancelled"

	TaskTransitionApplied          = "transitioned"
	TaskTransitionAlreadySatisfied = "already_review"

	ReviewTargetCodeDiff               = "code_diff"
	ReviewTargetCampaignReconciliation = "campaign_reconciliation"

	CampaignMembershipDirectSubtask = "direct_subtask"
	CampaignMembershipTag           = "campaign_tag"
)

var (
	ErrMissingProjectID          = errors.New("project_id is required")                 //nolint:gochecknoglobals
	ErrMissingTaskID             = errors.New("task_id is required")                    //nolint:gochecknoglobals
	ErrMissingActor              = errors.New("actor is required")                      //nolint:gochecknoglobals
	ErrMissingRound              = errors.New("review round not found")                 //nolint:gochecknoglobals
	ErrMissingFinding            = errors.New("review finding not found")               //nolint:gochecknoglobals
	ErrInvalidVerdict            = errors.New("invalid verdict")                        //nolint:gochecknoglobals
	ErrInvalidCategory           = errors.New("invalid category")                       //nolint:gochecknoglobals
	ErrInvalidStatus             = errors.New("invalid status")                         //nolint:gochecknoglobals
	ErrInvalidPacketKind         = errors.New("invalid packet_kind")                    //nolint:gochecknoglobals
	ErrInvalidTaskState          = errors.New("task is not reviewable for packet kind") //nolint:gochecknoglobals
	ErrUncheckedVerify           = errors.New("required verify item is unchecked")      //nolint:gochecknoglobals
	ErrFollowUpStatusMismatch    = errors.New("follow_up_task_id requires split_to_follow_up status")
	ErrMessageClientUnset        = errors.New("messages client is not configured") //nolint:gochecknoglobals
	ErrTaskClientUnset           = errors.New("tasks client is not configured")    //nolint:gochecknoglobals
	ErrProjectScopeClientUnset   = errors.New("projects client is not configured") //nolint:gochecknoglobals
	ErrGitHubChecksUnset         = errors.New("github check provider is not configured")
	ErrFinalizationConflict      = errors.New("review round was finalized with different decision identity")
	ErrStaleReviewRound          = errors.New("review round is no longer current")
	ErrReviewRequestTooLarge     = errors.New("review request exceeds the bounded payload budget")
	ErrUnresolvedFindings        = errors.New("looks_good requires no unresolved findings for the task")
	ErrActionableFinding         = errors.New("changes_requested requires an actionable finding in the current review round")
	ErrMissingCampaignChild      = errors.New("campaign child is missing")
	ErrMissingCampaignRound      = errors.New("campaign child review round is missing")
	ErrMissingCampaignRepository = errors.New("campaign repository is missing")
	ErrDuplicateCampaignChild    = errors.New("duplicate campaign child")
	ErrDuplicateCampaignRound    = errors.New("duplicate campaign review round")
	ErrDuplicateCampaignRepo     = errors.New("duplicate campaign repository")
	ErrStaleCampaignRound        = errors.New("campaign child review round is stale")
	ErrUnapprovedCampaignRound   = errors.New("campaign child review round is not approved")
	ErrBlockedCampaignChild      = errors.New("campaign child has unresolved blocking findings")
	ErrUnrelatedCampaignChild    = errors.New("task is not an explicit member of the campaign")
)

type ServiceError struct {
	err     error
	code    string
	field   string
	docsRef string
	status  int
}

func NewServiceError(err error, code string, status int) *ServiceError {
	return &ServiceError{err: err, code: code, status: status}
}

func validationError(err error, code string, field string, topic string) *ServiceError {
	return &ServiceError{
		err:     err,
		code:    code,
		field:   field,
		docsRef: fmt.Sprintf("tool_docs(\"post_review_packet_markdown\", \"%s\")", topic),
		status:  http.StatusBadRequest,
	}
}

func (e *ServiceError) Error() string   { return e.err.Error() }
func (e *ServiceError) Unwrap() error   { return e.err }
func (e *ServiceError) Code() string    { return e.code }
func (e *ServiceError) Field() string   { return e.field }
func (e *ServiceError) DocsRef() string { return e.docsRef }
func (e *ServiceError) HTTPStatus() int { return e.status }
func badRequest(err error) error        { return NewServiceError(err, "bad_request", http.StatusBadRequest) }

func notFound(err error, code string) error { return NewServiceError(err, code, http.StatusNotFound) }

func conflict(err error, code string) error { return NewServiceError(err, code, http.StatusConflict) }

type ReviewRound struct {
	ID                   int64
	ProjectID            string
	TaskID               int64
	RoundNumber          int
	RequestedBy          string
	TargetKind           string
	CampaignChildren     []CampaignReviewChild
	CampaignRepositories []CampaignRepository
	Branch               string
	BaseBranch           string
	TestsRun             []string
	Notes                string
	Verdict              string
	VerdictBy            string
	VerdictNotes         string
	RequestedAt          time.Time
	VerdictAt            *time.Time
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

type CampaignReviewChild struct {
	ProjectID       string `json:"project_id"`
	TaskID          int64  `json:"task_id"`
	ReviewRoundID   int64  `json:"review_round_id"`
	MembershipKind  string `json:"membership_kind"`
	ApprovedVerdict string `json:"approved_verdict"`
}

type CampaignRepository struct {
	Repository string `json:"repository"`
}

type ReviewFinding struct {
	ID              int64
	ProjectID       string
	FindingKey      string
	TaskID          int64
	ReviewRoundID   int64
	RoundNumber     int
	FindingNumber   int
	CreatedBy       string
	Category        string
	Summary         string
	Notes           string
	FileReferences  []string
	TestCommands    []string
	Status          string
	StatusUpdatedBy string
	StatusNotes     string
	StatusUpdatedAt *time.Time
	ResponseBy      string
	ResponseNotes   string
	ResponseAt      *time.Time
	FollowUpTaskID  *int64
	RunID           string
	SubagentRole    string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type ReviewPacket struct {
	ID                  int64
	ProjectID           string
	TaskID              int64
	ReviewRoundID       *int64
	PacketKind          string
	Sender              string
	MessageID           *int64
	FrontMatter         map[string]any
	TypedEnvelope       map[string]any
	MarkdownBody        string
	SourceMarkdown      string
	ValidationStatus    string
	ValidationErrors    []ValidationIssue
	IdempotencyKey      string
	CreatedAt           time.Time
	AcceptedAt          *time.Time
	TaskTransition      string
	ResultingTaskStatus string
}

// delivered reports whether the packet's message was posted and recorded.
func (p *ReviewPacket) delivered() bool {
	return p.ValidationStatus == PacketStatusAccepted && p.MessageID != nil
}

type TaskReviewTransition struct {
	Task       TaskContext
	Transition string
}

type ReviewFinalization struct {
	ID                     int64
	ProjectID              string
	TaskID                 int64
	ReviewRoundID          int64
	Verdict                string
	DecidedBy              string
	Notes                  string
	ThreadID               *int64
	RunID                  string
	SubagentRole           string
	TargetTaskStatus       string
	PacketID               int64
	IdempotencyKey         string
	MaterialDigest         string
	PacketIdempotencyKey   string
	State                  string
	MessageID              *int64
	PacketPostedAt         *time.Time
	TaskTransitionedAt     *time.Time
	CompletedAt            *time.Time
	LastErrorStep          string
	LastError              string
	MessageAttempts        int
	TaskTransitionAttempts int
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

type ReviewFinalizationReceipt struct {
	Finalization *ReviewFinalization
	Round        *ReviewRound
	Packet       *ReviewPacket
	TaskStatus   string
}

type ValidationIssue struct {
	Code    string `json:"code"`
	Field   string `json:"field"`
	Message string `json:"message"`
	DocsRef string `json:"docs_ref"`
}

type TaskContext struct {
	ID          int64     `json:"id"`
	ProjectID   string    `json:"project_id"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	Status      string    `json:"status"`
	Priority    int       `json:"priority"`
	ParentID    *int64    `json:"parent_id,omitempty"`
	Tags        []string  `json:"tags,omitempty"`
	AssignedTo  string    `json:"assigned_to,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// ReviewPipelineState is the Den-owned review projection for one task. Nil
// round and gate values are meaningful: the task is reviewable but the
// corresponding lifecycle has not been created.
type ReviewPipelineState struct {
	Task  TaskContext
	Round *ReviewRound
	Gate  *GitHubCheckGate
}

type CreatedTask struct {
	ID        int64  `json:"id"`
	ProjectID string `json:"project_id"`
	Title     string `json:"title"`
	Status    string `json:"status"`
}

type AppendedMessage struct {
	ID        int64  `json:"id"`
	ProjectID string `json:"project_id"`
	TaskID    *int64 `json:"task_id,omitempty"`
	Intent    string `json:"intent"`
}

type GitHubCheckGate struct {
	ID                         int64
	Attempt                    int
	ProjectID                  string
	TaskID                     int64
	Repository                 string
	CommitSHA                  string
	Ref                        string
	RequiredChecks             []string
	Status                     string
	RequestedBy                string
	AgentProfile               string
	AgentInstanceID            string
	SessionKey                 string
	TimeoutAt                  time.Time
	PollIntervalSeconds        int
	NextPollAt                 time.Time
	LastCheckedAt              *time.Time
	CompletedAt                *time.Time
	StatusURL                  string
	Summary                    string
	CheckRuns                  []GitHubCheckRun
	ObservedCheckRuns          []GitHubCheckRun
	MissingRequiredChecks      []string
	TerminalReason             string
	FailureSummary             string
	EvidenceMessageStatus      string
	EvidenceMessageID          *int64
	EvidenceMessageError       string
	EvidenceMessageAttemptedAt *time.Time
	CreatedAt                  time.Time
	UpdatedAt                  time.Time
}

type GitHubCheckRun struct {
	Name string `json:"name"`
	// HeadSHA is the commit the run belongs to. A gate may be satisfied by a
	// run on a later commit of its ref that contains the gated commit.
	HeadSHA     string     `json:"head_sha,omitempty"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion,omitempty"`
	URL         string     `json:"url,omitempty"`
	DetailsURL  string     `json:"details_url,omitempty"`
	Summary     string     `json:"summary,omitempty"`
	CreatedAt   *time.Time `json:"created_at,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

type GitHubCheckResult struct {
	Status                    string
	Summary                   string
	FailureSummary            string
	TerminalReason            string
	CheckRuns                 []GitHubCheckRun
	ObservedCheckRuns         []GitHubCheckRun
	MissingRequiredChecks     []string
	AllObservedChecksTerminal bool
	// SearchCutOff says why some later commits were not considered. It is empty
	// when all were, and already part of Summary or FailureSummary.
	SearchCutOff string
}

// ReopenGitHubCheckGateRequest returns a failed or timed-out gate to pending as
// a new attempt. Attempt is the attempt being replaced (compare-and-swap).
type ReopenGitHubCheckGateRequest struct {
	ID                  int64
	Attempt             int
	RequiredChecks      []string
	Ref                 string
	TimeoutAt           time.Time
	PollIntervalSeconds int
}

// GitHubChangeQuery asks whether required checks passed on code containing
// CommitSHA: the commit itself or, for checks it lacks, a later commit of Ref.
type GitHubChangeQuery struct {
	Repository     string
	CommitSHA      string
	Ref            string
	RequiredChecks []string
	// LaterCommitLimit bounds the later commits read for each check it lacks.
	LaterCommitLimit int
}

type GitHubCheckDiscovery struct {
	Repository                string
	CommitSHA                 string
	RequiredChecks            []string
	ConfigurationStatus       string
	Summary                   string
	ObservedCheckRuns         []GitHubCheckRun
	MissingRequiredChecks     []string
	AllObservedChecksTerminal bool
}

// GitHubCheckGateTerminalEvent is the immutable machine wake fact emitted once
// each time a gate attempt leaves pending. Its ID is the durable consumption cursor.
type GitHubCheckGateTerminalEvent struct {
	ID                    int64            `json:"id"`
	Schema                string           `json:"schema"`
	SchemaVersion         int              `json:"schema_version"`
	GateID                int64            `json:"gate_id"`
	Attempt               int              `json:"attempt"`
	ProjectID             string           `json:"project_id"`
	TaskID                int64            `json:"task_id"`
	Repository            string           `json:"repository"`
	CommitSHA             string           `json:"commit_sha"`
	Ref                   string           `json:"ref"`
	Status                string           `json:"status"`
	TerminalReason        string           `json:"terminal_reason"`
	RequiredChecks        []string         `json:"required_checks"`
	CheckRuns             []GitHubCheckRun `json:"check_runs"`
	ObservedCheckRuns     []GitHubCheckRun `json:"observed_check_runs"`
	MissingRequiredChecks []string         `json:"missing_required_checks"`
	Summary               string           `json:"summary,omitempty"`
	FailureSummary        string           `json:"failure_summary,omitempty"`
	RequestedBy           string           `json:"requested_by"`
	AgentProfile          string           `json:"agent_profile,omitempty"`
	AgentInstanceID       string           `json:"agent_instance_id,omitempty"`
	SessionKey            string           `json:"session_key,omitempty"`
	GateCreatedAt         time.Time        `json:"gate_created_at"`
	CompletedAt           time.Time        `json:"completed_at"`
	CreatedAt             time.Time        `json:"created_at"`
}

type ListGitHubCheckGateEventsQuery struct {
	ProjectID string
	TaskID    int64
	AfterID   int64
	Limit     int
}

type GitHubCheckGateEventPage struct {
	Events     []*GitHubCheckGateTerminalEvent `json:"events"`
	NextCursor int64                           `json:"next_cursor"`
	TimedOut   bool                            `json:"timed_out"`
}

type GitHubCheckGateWaitReceipt struct {
	Gate       *GitHubCheckGate              `json:"-"`
	Event      *GitHubCheckGateTerminalEvent `json:"event,omitempty"`
	NextCursor int64                         `json:"next_cursor"`
	Terminal   bool                          `json:"terminal"`
	TimedOut   bool                          `json:"timed_out"`
}

func validGitHubCheckGateStatus(status string) bool {
	switch status {
	case GitHubCheckGateStatusPending, GitHubCheckGateStatusPassed, GitHubCheckGateStatusFailed,
		GitHubCheckGateStatusTimedOut, GitHubCheckGateStatusSuperseded:
		return true
	default:
		return false
	}
}

func terminalGitHubCheckGateStatus(status string) bool {
	switch status {
	case GitHubCheckGateStatusPassed, GitHubCheckGateStatusFailed, GitHubCheckGateStatusTimedOut, GitHubCheckGateStatusSuperseded:
		return true
	default:
		return false
	}
}

func validVerdict(verdict string) bool {
	switch verdict {
	case VerdictChangesRequested, VerdictLooksGood, VerdictFollowUpNeeded, VerdictBlockedByDependency:
		return true
	default:
		return false
	}
}

func validCategory(category string) bool {
	switch category {
	case CategoryBlockingBug, CategoryAcceptanceGap, CategoryTestWeakness, CategoryFollowUpCandidate:
		return true
	default:
		return false
	}
}

func validFindingStatus(status string) bool {
	switch status {
	case StatusOpen, StatusClaimedFixed, StatusVerifiedFixed, StatusNotFixed, StatusSuperseded, StatusSplitToFollowUp:
		return true
	default:
		return false
	}
}

func resolvedStatus(status string) bool {
	return status == StatusVerifiedFixed || status == StatusSuperseded || status == StatusSplitToFollowUp
}

func validPacketKind(kind string) bool {
	switch kind {
	case PacketKindReviewRequest, PacketKindRereviewRequest, PacketKindReviewFindings, PacketKindResponse, PacketKindCompletion:
		return true
	default:
		return false
	}
}

func trimSlice(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			result = append(result, value)
		}
	}
	return result
}
