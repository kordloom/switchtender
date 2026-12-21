package run

import (
	"encoding/json"
	"fmt"
	"time"
)

// ApprovalAge is the approval age check a workflow step made as it started: when the approval that
// released it was given, and the project's limit then. The step's own start, stored beside it, is
// the time the approval's age was counted to.
type ApprovalAge struct {
	// ApprovedAt is when the approval that released the step was given.
	ApprovedAt time.Time `json:"approved_at"`
	// LimitHours is the project's limit when the step started, in hours.
	LimitHours int `json:"limit_hours"`
}

// Clone returns a copy that shares no memory with a, or nil for nil.
func (a *ApprovalAge) Clone() *ApprovalAge {
	if a == nil {
		return nil
	}
	out := *a
	return &out
}

// ApprovalAgeColumn renders a for storage, empty for nil.
func ApprovalAgeColumn(a *ApprovalAge) string {
	if a == nil {
		return ""
	}
	b, err := json.Marshal(a)
	if err != nil {
		return ""
	}
	return string(b)
}

// ParseApprovalAgeColumn reads back what ApprovalAgeColumn stored.
func ParseApprovalAgeColumn(s string) (*ApprovalAge, error) {
	if s == "" {
		return nil, nil
	}
	var out ApprovalAge
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, fmt.Errorf("parse approval age: %w", err)
	}
	return &out, nil
}
