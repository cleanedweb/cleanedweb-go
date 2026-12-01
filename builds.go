package cleanedweb

import (
	"fmt"
	"strings"
	"time"
)

// Build states. Before a job exists a build is BuildInspecting (reading the page) or
// BuildCreating (waiting for the build to start); then it has the job's own state.
const (
	BuildInspecting = "inspecting"
	BuildCreating   = "creating"
	BuildQueued     = "queued"
	BuildRunning    = "running"
	BuildSucceeded  = "succeeded"
	BuildFailed     = "failed"
	BuildCancelled  = "cancelled"
)

// Timing of the build calls: how long the server holds a status read, and the waits between reads.
const (
	builderPath             = "/api/builder"
	holdSeconds             = 30
	minBuildPoll            = time.Second
	inspectionPollFirst     = 2 * time.Second
	inspectionPollCeiling   = 15 * time.Second
	inspectionPollGrowth    = 1.5
	defaultPreviewLimitWait = defaultPoll
)

// Draft is a preview of a URL (POST /api/builder/previews): the page is inspected, then built.
type Draft struct {
	DraftID string
	State   string
	// Inspection is the page inspection; its "status" is InspectionStatus.
	Inspection Object
	// Failure is the typed failure of the draft, when it has one.
	Failure Object
	// JobID names the build job once one was started for this draft.
	JobID string
	Raw   Object
}

func newDraft(raw Object) *Draft {
	return &Draft{DraftID: str(raw, "draft_id"), State: str(raw, "state"), Inspection: obj(raw, "inspection"),
		Failure: nonEmpty(obj(raw, "failure")), JobID: str(raw, "job_id"), Raw: raw}
}

// InspectionStatus is inspection.status: empty while unknown, then for example "ready",
// "unsupported", "needs_scope" or "failed".
func (d *Draft) InspectionStatus() string { return str(d.Inspection, "status") }

// Build is where building an API from a URL stands.
//
// State is BuildInspecting or BuildCreating before a job exists, then the job's own BuildQueued,
// BuildRunning, BuildSucceeded, BuildFailed or BuildCancelled. DraftID and JobID are the resume
// handles (Apis.Resume, Apis.GetBuild). On BuildSucceeded, SourceID is the new API: run it with
// Sources.Run. A build that is not terminal (NoWait, PollTimeout passed) is continued, never
// started again.
type Build struct {
	DraftID string
	JobID   string
	State   string
	// SourceID, Version and Schema are set on a succeeded build.
	SourceID string
	Version  string
	Schema   Object
	// ErrorCode and Failure describe a failed or cancelled build.
	ErrorCode string
	Failure   Object
	Progress  Object
	// QueuePosition is the place in the build queue while the build waits to start, else nil.
	QueuePosition *int
	// Raw is the last body read (a succeeded build also holds the result under "result").
	Raw Object
}

func newBuildFromJob(job Object, draftID string) *Build {
	b := &Build{DraftID: draftID, JobID: str(job, "job_id"), State: str(job, "state"), SourceID: str(job, "source_id"),
		ErrorCode: str(job, "error_code"), Failure: nonEmpty(obj(job, "failure")), Progress: obj(job, "progress"), Raw: job}
	b.Version = str(job, "definition_version")
	if b.Version == "" {
		b.Version = str(job, "version")
	}
	if schema := obj(job, "schema"); schema != nil {
		b.Schema = schema
	}
	b.QueuePosition = queuePosition(job)
	return b
}

func queuePosition(o Object) *int {
	if f, ok := numberToFloat(o["queue_position"]); ok {
		n := int(f)
		return &n
	}
	return nil
}

// Terminal reports whether the build ended: succeeded, failed or cancelled.
func (b *Build) Terminal() bool {
	return b.State == BuildSucceeded || b.State == BuildFailed || b.State == BuildCancelled
}

// Succeeded reports whether the build succeeded.
func (b *Build) Succeeded() bool { return b.State == BuildSucceeded }

// BuildFailedError means building an API ended without one: the build failed or was cancelled, or
// the page could not be inspected. Building again from the same URL starts a new preview (and counts
// against the preview limit). Match it with errors.Is(err, ErrBuildFailed) or errors.As.
type BuildFailedError struct {
	// Code is the stable reason code, Reason the specific code-only reason (empty when it adds
	// nothing) and Stage where it stopped: "inspection", "create" or the build's own stage.
	Code, Reason, Stage string
	// DraftID and JobID are the handles; Build is the last state.
	DraftID, JobID string
	Build          *Build
}

// Error implements error.
func (e *BuildFailedError) Error() string {
	var b strings.Builder
	b.WriteString("cleanedweb: build failed: " + e.Code)
	if e.Reason != "" && e.Reason != e.Code {
		b.WriteString(" (" + e.Reason + ")")
	}
	if e.Stage != "" {
		b.WriteString(" at " + e.Stage)
	}
	return b.String()
}

// Is matches ErrBuildFailed.
func (e *BuildFailedError) Is(target error) bool { return target == ErrBuildFailed }

func nonEmpty(o Object) Object {
	if len(o) == 0 {
		return nil
	}
	return o
}

// truthy is the text of a JSON value that Python would call true, else "".
func truthy(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return ""
	case float64:
		if x == 0 {
			return ""
		}
	}
	return fmt.Sprint(v)
}

// failureParts is (code, reason, stage) of a typed failure object (a draft's or a job's failure).
func failureParts(failure Object, fallback string) (code, reason, stage string) {
	code = truthy(failure["code"])
	if code == "" {
		code = truthy(failure["reason"])
	}
	if code == "" {
		code = fallback
	}
	if r, ok := failure["reason"].(string); ok && r != code {
		reason = r
	}
	stage = str(failure, "stage")
	if stage == "" {
		stage = str(failure, "step")
	}
	return code, reason, stage
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// inspectionError is the error of an inspection that ended without a buildable page, or nil.
func inspectionError(d *Draft) *BuildFailedError {
	status := d.InspectionStatus()
	switch {
	case d.Failure != nil && inspecting(status):
		code, reason, stage := failureParts(d.Failure, "inspection_failed")
		return &BuildFailedError{Code: code, Reason: reason, Stage: firstNonEmpty(stage, "inspection"), DraftID: d.DraftID,
			Build: &Build{DraftID: d.DraftID, State: BuildFailed, Failure: d.Failure}}
	case status == "unsupported" || status == "needs_scope" || status == "failed":
		failure := obj(d.Inspection, "failure")
		code, reason, stage := failureParts(failure, status)
		if reason == "" && code != status {
			reason = status
		}
		if len(failure) == 0 {
			failure = Object{"code": code}
		}
		return &BuildFailedError{Code: code, Reason: reason, Stage: firstNonEmpty(stage, "inspection"), DraftID: d.DraftID,
			Build: &Build{DraftID: d.DraftID, State: BuildFailed, Failure: failure}}
	}
	return nil
}

// inspecting is true for an inspection.status that means the page is still being read.
func inspecting(status string) bool {
	switch status {
	case "", "queued", "running", "inspecting":
		return true
	}
	return false
}

// jobError is the error of a job that ended failed or cancelled.
func jobError(b *Build) *BuildFailedError {
	code, reason, stage := failureParts(b.Failure, firstNonEmpty(b.ErrorCode, b.State))
	if b.Failure == nil && b.ErrorCode != "" {
		code = b.ErrorCode
	}
	fallbackStage := "build"
	if b.State == BuildCancelled {
		fallbackStage = "cancelled"
	}
	return &BuildFailedError{Code: code, Reason: reason, Stage: firstNonEmpty(stage, fallbackStage), DraftID: b.DraftID, JobID: b.JobID, Build: b}
}

// createRefusal is the error of an idle create with no job: the creation stopped, and its reason is
// the draft's failure or the status's "refused".
func createRefusal(status Object, d *Draft) *BuildFailedError {
	var failure Object
	switch refused := status["refused"].(type) {
	default:
		if d != nil && d.Failure != nil {
			failure = d.Failure
		}
	case map[string]any:
		if d != nil && d.Failure != nil {
			failure = d.Failure
		} else {
			failure = refused
		}
	case string:
		if d != nil && d.Failure != nil {
			failure = d.Failure
		} else {
			failure = Object{"code": refused}
		}
	}
	code, reason, stage := failureParts(failure, "build_not_started")
	draftID := ""
	if d != nil {
		draftID = d.DraftID
	}
	if len(failure) == 0 {
		failure = Object{"code": code}
	}
	return &BuildFailedError{Code: code, Reason: reason, Stage: firstNonEmpty(stage, "create"), DraftID: draftID,
		Build: &Build{DraftID: draftID, State: BuildFailed, Failure: failure}}
}
