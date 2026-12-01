package cleanedweb

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ApisService turns a URL into an API of your own: inspect the page, build it, read its SourceID.
//
// It needs a personal API key with the creation scopes "discover" and "build" (the console's
// "Create APIs" option); a key with only the run scope is refused with IsScopeRequired. The key is
// sent to the app URL (WithAppURL), which serves the builder routes. The create request is sent once
// per page: waiting only reads, and DraftID and JobID are the handles to continue with (Resume,
// GetBuild). Builds are slow (minutes); previews are limited per hour (IsPreviewLimit).
//
// The routes are POST /api/builder/previews, then GET /api/builder/previews/{draft_id} until the
// inspection ends; POST .../create with {} (the router's choice) and GET .../create until it names
// a job; GET /api/builder/builds/{job_id} until the job ends, then GET .../result for the SourceID,
// Version and Schema.
type ApisService struct{ c *Client }

// BuildProgressFunc is called with each read of a build (Build.State says where it stands).
type BuildProgressFunc func(*Build)

// CreateParams are the options of Apis.Create.
type CreateParams struct {
	// Want says in your own words what the records are.
	Want string
	// PageKind and Country are optional hints for the inspection.
	PageKind string
	Country  string
	// NoWait returns right after the preview is accepted (State BuildInspecting).
	NoWait bool
	// PollTimeout stops waiting after this long and returns the unfinished build; continue it with
	// Resume (it never starts a second build). Zero waits until the build ends or ctx is done.
	PollTimeout time.Duration
	// OnProgress is called at each read.
	OnProgress BuildProgressFunc
}

// ResumeParams are the options of Apis.Resume. JobID wins over DraftID.
type ResumeParams struct {
	DraftID     string
	JobID       string
	PollTimeout time.Duration
	OnProgress  BuildProgressFunc
}

// CreateManyParams are the options of Apis.CreateMany.
type CreateManyParams struct {
	CreateParams
	// NoLimitWait returns the preview-limit error instead of waiting out the server's Retry-After.
	NoLimitWait bool
	// MaxLimitWait returns the preview-limit error when the wait would be longer than this (zero: no limit).
	MaxLimitWait time.Duration
}

// GetBuildParams are the options of Apis.GetBuild.
type GetBuildParams struct {
	// Wait lets the server hold the read up to 30 seconds for a change.
	Wait bool
}

func (s *ApisService) call(ctx context.Context, method, suffix string, body any, hold bool) (Object, error) {
	r := &request{method: method, url: s.c.appURL + builderPath + suffix, auth: true, body: body}
	if hold {
		secs := holdSeconds
		r.query = url.Values{"wait": {strconv.Itoa(secs)}}
		r.timeout = s.c.runTimeout(&secs)
	}
	resp, err := s.c.do(ctx, r)
	if err != nil {
		return nil, err
	}
	var raw Object
	if err := decodeNumbers(resp.body, &raw); err != nil || raw == nil {
		return nil, &APIError{Kind: KindAPIStatus, StatusCode: resp.status,
			Message: method + " " + builderPath + suffix + " answered without a JSON object", Body: truncateBytes(resp.body, 1024)}
	}
	return raw, nil
}

func (s *ApisService) draft(raw Object) (*Draft, error) {
	d := newDraft(raw)
	if d.DraftID == "" {
		return nil, &APIError{Kind: KindAPIStatus, StatusCode: http.StatusOK, Message: "the preview answer carried no draft_id"}
	}
	return d, nil
}

func (s *ApisService) wait(ctx context.Context, d time.Duration) error {
	if err := s.c.sleep(ctx, d); err != nil {
		return &ConnectionError{Err: err}
	}
	return nil
}

func notify(on BuildProgressFunc, b *Build) {
	if on != nil {
		on(b)
	}
}

func deadlineAfter(timeout time.Duration) time.Time {
	if timeout <= 0 {
		return time.Time{}
	}
	return time.Now().Add(timeout)
}

// outOfTime is true when sleeping d more would pass the deadline (zero deadline: never).
func outOfTime(deadline time.Time, d time.Duration) bool {
	return !deadline.IsZero() && time.Now().Add(d).After(deadline)
}

// GetDraft reads a preview (GET /api/builder/previews/{draft_id}): its inspection and failure.
func (s *ApisService) GetDraft(ctx context.Context, draftID string) (*Draft, error) {
	raw, err := s.call(ctx, http.MethodGet, "/previews/"+seg(draftID), nil, false)
	if err != nil {
		return nil, err
	}
	return s.draft(raw)
}

// GetBuild reads a build job once. A succeeded build also carries SourceID, Version and Schema. A
// failed build is returned, not an error.
func (s *ApisService) GetBuild(ctx context.Context, jobID string, p *GetBuildParams) (*Build, error) {
	job, err := s.call(ctx, http.MethodGet, "/builds/"+seg(jobID), nil, p != nil && p.Wait)
	if err != nil {
		return nil, err
	}
	b := newBuildFromJob(job, "")
	if b.JobID == "" {
		b.JobID = jobID
	}
	if b.Succeeded() {
		if err := s.withResult(ctx, b); err != nil {
			return nil, err
		}
	}
	return b, nil
}

func (s *ApisService) withResult(ctx context.Context, b *Build) error {
	result, err := s.call(ctx, http.MethodGet, "/builds/"+seg(b.JobID)+"/result", nil, false)
	if err != nil {
		return err
	}
	b.SourceID = firstNonEmpty(str(result, "source_id"), b.SourceID)
	b.Version = firstNonEmpty(str(result, "version"), b.Version)
	if schema := obj(result, "schema"); schema != nil {
		b.Schema = schema
	}
	raw := Object{}
	for k, v := range b.Raw {
		raw[k] = v
	}
	raw["result"] = result
	b.Raw = raw
	return nil
}

// Create builds an API from rawURL (a careers page, a listing, a catalog page).
//
// It inspects the page, starts the build with the router's choice (every observed field) and waits
// until the build ends, then returns it with SourceID, Version and Schema. It returns a
// *BuildFailedError when the page cannot be built or the build fails (the error carries the
// Build), an error for which IsPreviewLimit is true when the hourly preview limit is used up, and
// one for which IsScopeRequired is true for a key without the "discover" and "build" scopes.
// CreateParams.NoWait and PollTimeout return an unfinished build instead: continue it with Resume.
func (s *ApisService) Create(ctx context.Context, rawURL string, p *CreateParams) (*Build, error) {
	var cp CreateParams
	if p != nil {
		cp = *p
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, invalidArgument("url must be a non-empty string")
	}
	body := map[string]any{"url": rawURL}
	for k, v := range map[string]string{"want": cp.Want, "page_kind": cp.PageKind, "country": cp.Country} {
		if v != "" {
			body[k] = v
		}
	}
	raw, err := s.call(ctx, http.MethodPost, "/previews", body, false)
	if err != nil {
		return nil, err
	}
	draft, err := s.draft(raw)
	if err != nil {
		return nil, err
	}
	if cp.NoWait {
		return &Build{DraftID: draft.DraftID, State: BuildInspecting, Raw: draft.Raw}, nil
	}
	return s.drive(ctx, draft, deadlineAfter(cp.PollTimeout), cp.OnProgress, true)
}

// Resume continues a build from its handle (JobID wins over DraftID) and waits for its end.
//
// With a DraftID it reads where the build stands: waiting for the page, for the build to start, or
// for the job; the create request is sent again only when nothing started it.
func (s *ApisService) Resume(ctx context.Context, p *ResumeParams) (*Build, error) {
	if p == nil || (p.DraftID == "" && p.JobID == "") {
		return nil, invalidArgument("give DraftID or JobID")
	}
	deadline := deadlineAfter(p.PollTimeout)
	if p.JobID != "" {
		return s.follow(ctx, p.DraftID, p.JobID, deadline, p.OnProgress)
	}
	draft, err := s.GetDraft(ctx, p.DraftID)
	if err != nil {
		return nil, err
	}
	return s.drive(ctx, draft, deadline, p.OnProgress, false)
}

// CreateMany builds one API per URL, one after the other, and returns a Build per URL in order.
//
// A failed build is returned (State BuildFailed, Failure), not an error, so one bad page does not
// stop the rest. When the hourly preview limit answers 429 it waits the server's Retry-After and
// sends the same URL again (CreateManyParams.NoLimitWait returns the error instead; so does a wait
// above MaxLimitWait). Any other error stops it and is returned with the builds so far.
func (s *ApisService) CreateMany(ctx context.Context, urls []string, p *CreateManyParams) ([]*Build, error) {
	var mp CreateManyParams
	if p != nil {
		mp = *p
	}
	builds := make([]*Build, 0, len(urls))
	for _, u := range urls {
		for {
			build, err := s.Create(ctx, u, &mp.CreateParams)
			if err == nil {
				builds = append(builds, build)
				break
			}
			var failed *BuildFailedError
			var apiErr *APIError
			switch {
			case errors.As(err, &failed):
				b := failed.Build
				if b == nil {
					b = &Build{State: BuildFailed}
				}
				builds = append(builds, b)
			case errors.As(err, &apiErr) && apiErr.IsPreviewLimit():
				delay := defaultPreviewLimitWait
				if apiErr.hasRetryAfter {
					delay = apiErr.RetryAfter
				}
				if mp.NoLimitWait || (mp.MaxLimitWait > 0 && delay > mp.MaxLimitWait) {
					return builds, err
				}
				if delay < minPoll {
					delay = minPoll
				}
				if werr := s.wait(ctx, delay); werr != nil {
					return builds, werr
				}
				continue
			default:
				return builds, err
			}
			break
		}
	}
	return builds, nil
}

// drive inspects, starts and follows. postCreate false decides from the create status.
func (s *ApisService) drive(ctx context.Context, draft *Draft, deadline time.Time, on BuildProgressFunc, postCreate bool) (*Build, error) {
	draftID := draft.DraftID
	jobID := draft.JobID
	if jobID == "" {
		delay := inspectionPollFirst
		for inspecting(draft.InspectionStatus()) && draft.Failure == nil {
			notify(on, &Build{DraftID: draftID, State: BuildInspecting, Raw: draft.Raw})
			if outOfTime(deadline, delay) {
				return &Build{DraftID: draftID, State: BuildInspecting, Raw: draft.Raw}, nil
			}
			if err := s.wait(ctx, delay); err != nil {
				return nil, err
			}
			if delay = time.Duration(float64(delay) * inspectionPollGrowth); delay > inspectionPollCeiling {
				delay = inspectionPollCeiling
			}
			var err error
			if draft, err = s.GetDraft(ctx, draftID); err != nil {
				return nil, err
			}
		}
		if e := inspectionError(draft); e != nil {
			return nil, e
		}
		jobID = draft.JobID
	}
	if jobID == "" {
		if draft.Failure != nil { // the creation already ended on a failure: not resent
			return nil, createRefusal(Object{}, draft)
		}
		var err error
		if jobID, err = s.start(ctx, draftID, deadline, on, postCreate); err != nil {
			return nil, err
		}
		if jobID == "" {
			return &Build{DraftID: draftID, State: BuildCreating}, nil
		}
	}
	return s.follow(ctx, draftID, jobID, deadline, on)
}

// start returns the job id of the build of this draft, starting it once if nothing did. An empty id
// without an error means the deadline passed while the creation was still running.
func (s *ApisService) start(ctx context.Context, draftID string, deadline time.Time, on BuildProgressFunc, postCreate bool) (string, error) {
	suffix := "/previews/" + seg(draftID) + "/create"
	var status Object
	var err error
	if postCreate {
		status, err = s.call(ctx, http.MethodPost, suffix, map[string]any{}, false)
	} else {
		if status, err = s.call(ctx, http.MethodGet, suffix, nil, false); err != nil {
			return "", err
		}
		if str(status, "state") == "idle" && str(status, "job_id") == "" {
			draft, derr := s.GetDraft(ctx, draftID)
			if derr != nil {
				return "", derr
			}
			if draft.JobID != "" {
				return draft.JobID, nil
			}
			if draft.Failure != nil {
				return "", createRefusal(status, draft)
			}
			status, err = s.call(ctx, http.MethodPost, suffix, map[string]any{}, false)
		}
	}
	for {
		if err != nil {
			return "", err
		}
		if id := str(status, "job_id"); id != "" {
			return id, nil
		}
		if str(status, "state") == "idle" { // it ended with no job: the draft says why
			draft, derr := s.GetDraft(ctx, draftID)
			if derr != nil {
				return "", derr
			}
			if draft.JobID != "" {
				return draft.JobID, nil
			}
			return "", createRefusal(status, draft)
		}
		notify(on, &Build{DraftID: draftID, State: BuildCreating, Raw: status, QueuePosition: queuePosition(status)})
		if outOfTime(deadline, minBuildPoll) {
			return "", nil
		}
		if err := s.wait(ctx, minBuildPoll); err != nil {
			return "", err
		}
		status, err = s.call(ctx, http.MethodGet, suffix, nil, true)
	}
}

func (s *ApisService) follow(ctx context.Context, draftID, jobID string, deadline time.Time, on BuildProgressFunc) (*Build, error) {
	var build *Build
	for {
		job, err := s.call(ctx, http.MethodGet, "/builds/"+seg(jobID), nil, true)
		if err != nil {
			return nil, err
		}
		build = newBuildFromJob(job, draftID)
		if build.JobID == "" {
			build.JobID = jobID
		}
		notify(on, build)
		if build.Terminal() {
			break
		}
		if outOfTime(deadline, minBuildPoll) {
			return build, nil
		}
		if err := s.wait(ctx, minBuildPoll); err != nil {
			return nil, err
		}
	}
	if !build.Succeeded() {
		return nil, jobError(build)
	}
	if err := s.withResult(ctx, build); err != nil {
		return nil, err
	}
	return build, nil
}
