package connector

import (
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
)

// StageStatus is the strongest evidence available for a procedure.
// A confirmed effect and a subsequent cleanup error can coexist.
type StageStatus string

// Procedure outcomes. The zero value represents no attempted command.
const (
	StageNotAttempted StageStatus = ""
	StageUnanswered   StageStatus = "unanswered"
	StageRejected     StageStatus = "rejected"
	StageUnconfirmed  StageStatus = "unconfirmed"
	StageConfirmed    StageStatus = "confirmed"
	StagePending      StageStatus = "pending"
)

// StageResult contains no response bodies, commands or captured values.
// Attempted and Sent describe whether any command entered the transport
// or completed its write. Neither is a device acknowledgement.
type StageResult struct {
	Status     StageStatus  `json:"status"`
	Attempted  bool         `json:"attempted"`
	Sent       bool         `json:"sent"`
	Unanswered bool         `json:"unanswered"`
	Failure    failure.Code `json:"failure,omitempty"`
}

// NeedsReview reports an unresolved effect, including a pending commit.
func (r StageResult) NeedsReview() bool {
	return r.Unanswered || r.Status == StageUnanswered || r.Status == StagePending || r.Status == StageUnconfirmed
}

func stageOf(rec terminal.Receipt, err error) StageResult {
	r := StageResult{Failure: failure.Primary(err), Attempted: len(rec.Responses) > 0}
	if r.Failure != failure.CodeUnset && !r.Failure.Valid() {
		r.Failure = failure.CodeInternal
	}
	for _, resp := range rec.Responses {
		r.Sent = r.Sent || resp.Sent
		r.Unanswered = r.Unanswered || resp.Verdict == terminal.Unanswered
	}
	switch {
	case rec.Evidence == "commit_pending" || !rec.Deadline.IsZero():
		r.Status = StagePending
	case rec.Evidence != "":
		r.Status = StageConfirmed
	case r.Unanswered:
		r.Status = StageUnanswered
	case !r.Attempted:
		r.Status = StageNotAttempted
	case r.Failure == failure.CodeRejected:
		r.Status = StageRejected
	default:
		r.Status = StageUnconfirmed
	}
	return r
}
