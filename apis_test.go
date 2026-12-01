package cleanedweb

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testDraftID = "draft_0123456789abcdef"
	testJobID   = "job_0123456789abcdef"
	testSource  = "src_0123456789abcdef0123456789"
	testVersion = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	testPage    = "https://careers.example.org/jobs"
	builderBase = "/api/builder"
)

func draftBody(status string, extra map[string]any) map[string]any {
	state := "inspected"
	if status == "" || status == "running" || status == "queued" || status == "inspecting" {
		state = "inspecting"
	}
	inspection := map[string]any{}
	if status != "" {
		inspection["status"] = status
	}
	body := map[string]any{"draft_id": testDraftID, "state": state, "inspection": inspection}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

func jobBody(state string, extra map[string]any) map[string]any {
	body := map[string]any{"job_id": testJobID, "state": state, "source_id": nil, "definition_version": nil, "error_code": nil,
		"progress": map[string]any{"state": state}}
	if state == "succeeded" {
		body["source_id"], body["definition_version"] = testSource, testVersion
	}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

var resultBody = map[string]any{"source_id": testSource, "version": testVersion,
	"schema": map[string]any{"type": "object", "properties": map[string]any{"title": map[string]any{"type": "string"}}}}

// builderServer answers the builder routes from per-route queues: each call takes the next body, the
// last one repeats. It records every call.
type builderServer struct {
	mu     sync.Mutex
	routes map[string][]routeAnswer
	calls  map[string][]recordedCall
}

type routeAnswer struct {
	status int
	header map[string]string
	body   any
}

type recordedCall struct {
	query string
	auth  string
	body  string
}

func ok(body any) routeAnswer { return routeAnswer{status: 200, body: body} }

func newBuilderServer(routes map[string][]routeAnswer) *builderServer {
	return &builderServer{routes: routes, calls: map[string][]recordedCall{}}
}

func (b *builderServer) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + strings.TrimPrefix(r.URL.Path, builderBase)
		data, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		b.calls[key] = append(b.calls[key], recordedCall{query: r.URL.RawQuery, auth: r.Header.Get("Authorization"), body: string(data)})
		queue := b.routes[key]
		n := len(b.calls[key])
		b.mu.Unlock()
		if len(queue) == 0 {
			t.Errorf("unexpected request %s", key)
			http.NotFound(w, r)
			return
		}
		if n > len(queue) {
			n = len(queue)
		}
		a := queue[n-1]
		for k, v := range a.header {
			w.Header().Set(k, v)
		}
		writeJSON(w, a.status, a.body)
	}
}

func (b *builderServer) count(key string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.calls[key])
}

func (b *builderServer) call(key string, i int) recordedCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[key][i]
}

const (
	routePreview = "POST /previews"
	routeDraft   = "GET /previews/" + testDraftID
	routeCreate  = "POST /previews/" + testDraftID + "/create"
	routeStatus  = "GET /previews/" + testDraftID + "/create"
	routeJob     = "GET /builds/" + testJobID
	routeResult  = "GET /builds/" + testJobID + "/result"
)

func happyRoutes() map[string][]routeAnswer {
	return map[string][]routeAnswer{
		routePreview: {{status: 201, body: draftBody("running", nil)}},
		routeDraft:   {ok(draftBody("running", nil)), ok(draftBody("ready", nil))},
		routeCreate:  {{status: 202, body: map[string]any{"state": "running"}}},
		routeStatus:  {ok(map[string]any{"state": "running"}), ok(map[string]any{"state": "started", "job_id": testJobID})},
		routeJob:     {ok(jobBody("queued", nil)), ok(jobBody("running", nil)), ok(jobBody("succeeded", nil))},
		routeResult:  {ok(resultBody)},
	}
}

func newApisClient(t *testing.T, routes map[string][]routeAnswer, opts ...Option) (*Client, *builderServer, *[]time.Duration) {
	t.Helper()
	srv := newBuilderServer(routes)
	c, sleeps := newTestClient(t, srv.handler(t), opts...)
	c.appURL = c.baseURL // the builder routes live on the app URL; the test server answers both
	return c, srv, sleeps
}

func TestApisCreateDrivesInspectCreateBuildResult(t *testing.T) {
	c, srv, sleeps := newApisClient(t, happyRoutes())
	var seen []string
	build, err := c.Apis.Create(context.Background(), testPage, &CreateParams{Want: "open jobs", OnProgress: func(b *Build) { seen = append(seen, b.State) }})
	if err != nil {
		t.Fatal(err)
	}
	if !build.Succeeded() || !build.Terminal() || build.SourceID != testSource || build.Version != testVersion || build.DraftID != testDraftID || build.JobID != testJobID {
		t.Fatalf("build = %+v", build)
	}
	if build.Schema["type"] != "object" {
		t.Errorf("schema = %v", build.Schema)
	}
	if n := srv.count(routeCreate); n != 1 { // waiting only reads: the create POST is never repeated
		t.Errorf("create POSTs = %d", n)
	}
	if n := srv.count(routePreview); n != 1 {
		t.Errorf("preview POSTs = %d", n)
	}
	var preview map[string]any
	_ = json.Unmarshal([]byte(srv.call(routePreview, 0).body), &preview)
	if len(preview) != 2 || preview["url"] != testPage || preview["want"] != "open jobs" {
		t.Errorf("preview body = %v", preview)
	}
	if got := srv.call(routeCreate, 0).body; strings.TrimSpace(got) != "{}" {
		t.Errorf("create body = %q", got)
	}
	if got := srv.call(routePreview, 0).auth; got != "Bearer cw_test_key" {
		t.Errorf("auth = %q", got)
	}
	if got := srv.call(routeJob, 0).query; got != "wait=30" {
		t.Errorf("job query = %q", got)
	}
	want := "inspecting inspecting creating creating queued running succeeded"
	if got := strings.Join(seen, " "); got != want {
		t.Errorf("progress = %q, want %q", got, want)
	}
	if len(*sleeps) == 0 || (*sleeps)[0] != 2*time.Second {
		t.Errorf("sleeps = %v", *sleeps)
	}
}

func TestApisCreateSendsKeyToTheAppURLOnly(t *testing.T) {
	var got []string
	var mu sync.Mutex
	record := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			got = append(got, name+":"+r.URL.Path+":"+r.Header.Get("Authorization"))
			mu.Unlock()
			writeJSON(w, 201, draftBody("running", nil))
		}
	}
	apiC, _ := newTestClient(t, record("api"))
	appC, _ := newTestClient(t, record("app"))
	c := New(WithAPIKey("cw_k"), WithBaseURL(apiC.baseURL), WithAppURL(appC.baseURL))
	if _, err := c.Apis.Create(context.Background(), testPage, &CreateParams{NoWait: true}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "app:/api/builder/previews:Bearer cw_k" {
		t.Errorf("requests = %v", got)
	}
	if New().appURL != DefaultAppURL {
		t.Errorf("default app URL = %q", New().appURL)
	}
}

func TestApisCreateInspectionUnsupportedFails(t *testing.T) {
	c, srv, _ := newApisClient(t, map[string][]routeAnswer{
		routePreview: {{status: 201, body: draftBody("unsupported", map[string]any{"inspection": map[string]any{"status": "unsupported", "failure": map[string]any{"code": "no_gateway"}}})}},
	})
	_, err := c.Apis.Create(context.Background(), testPage, nil)
	var failed *BuildFailedError
	if !errors.As(err, &failed) || !errors.Is(err, ErrBuildFailed) {
		t.Fatalf("err = %v", err)
	}
	if failed.Code != "no_gateway" || failed.Stage != "inspection" || failed.DraftID != testDraftID || failed.Build.State != BuildFailed {
		t.Errorf("error = %+v", failed)
	}
	if srv.count(routeCreate) != 0 {
		t.Error("create was sent for an unsupported page")
	}
	if !strings.Contains(err.Error(), "no_gateway") || !strings.HasSuffix(err.Error(), "at inspection") {
		t.Errorf("message = %q", err)
	}
}

func TestApisCreateTypedInspectionFailure(t *testing.T) {
	c, _, _ := newApisClient(t, map[string][]routeAnswer{
		routePreview: {{status: 201, body: draftBody("", nil)}},
		routeDraft:   {ok(draftBody("", map[string]any{"state": "inspection_unknown", "failure": map[string]any{"step": "inspection", "code": "page_blocked"}}))},
	})
	_, err := c.Apis.Create(context.Background(), testPage, nil)
	var failed *BuildFailedError
	if !errors.As(err, &failed) || failed.Code != "page_blocked" || failed.Stage != "inspection" {
		t.Fatalf("err = %v", err)
	}
}

func TestApisFailedBuildCarriesCodeReasonStage(t *testing.T) {
	failure := map[string]any{"code": "records_not_found", "reason": "no_record_collection", "stage": "record_preview"}
	c, _, _ := newApisClient(t, map[string][]routeAnswer{
		routePreview: {{status: 201, body: draftBody("ready", nil)}},
		routeCreate:  {ok(map[string]any{"state": "started", "job_id": testJobID})},
		routeJob:     {ok(jobBody("running", nil)), ok(jobBody("failed", map[string]any{"error_code": "build_failed", "failure": failure}))},
	})
	_, err := c.Apis.Create(context.Background(), testPage, nil)
	var failed *BuildFailedError
	if !errors.As(err, &failed) {
		t.Fatalf("err = %v", err)
	}
	if failed.Code != "records_not_found" || failed.Reason != "no_record_collection" || failed.Stage != "record_preview" || failed.JobID != testJobID || failed.Build.State != BuildFailed {
		t.Errorf("error = %+v", failed)
	}
	if !strings.Contains(err.Error(), "records_not_found (no_record_collection) at record_preview") {
		t.Errorf("message = %q", err)
	}
}

func TestApisCancelledBuildFails(t *testing.T) {
	c, _, _ := newApisClient(t, map[string][]routeAnswer{
		routePreview: {{status: 201, body: draftBody("ready", nil)}},
		routeCreate:  {ok(map[string]any{"state": "started", "job_id": testJobID})},
		routeJob:     {ok(jobBody("cancelled", map[string]any{"error_code": "cancelled"}))},
	})
	_, err := c.Apis.Create(context.Background(), testPage, nil)
	var failed *BuildFailedError
	if !errors.As(err, &failed) || failed.Code != "cancelled" || failed.Stage != "cancelled" || failed.Build.State != BuildCancelled {
		t.Fatalf("err = %v (%+v)", err, failed)
	}
}

func TestApisCreateEndingIdleWithoutAJobFailsWithTheDraftsFailure(t *testing.T) {
	c, _, _ := newApisClient(t, map[string][]routeAnswer{
		routePreview: {{status: 201, body: draftBody("ready", nil)}},
		routeCreate:  {{status: 202, body: map[string]any{"state": "running"}}},
		routeStatus:  {ok(map[string]any{"state": "idle"})},
		routeDraft:   {ok(draftBody("ready", map[string]any{"failure": map[string]any{"code": "catalog_create_failed", "step": "record-preview"}}))},
	})
	_, err := c.Apis.Create(context.Background(), testPage, nil)
	var failed *BuildFailedError
	if !errors.As(err, &failed) || failed.Code != "catalog_create_failed" || failed.Stage != "record-preview" {
		t.Fatalf("err = %v", err)
	}
}

func TestApisPollTimeoutReturnsUnfinishedThenResumeNeverResendsCreate(t *testing.T) {
	routes := happyRoutes()
	// Nothing started the creation yet when Resume reads its status: it is sent once.
	routes[routeStatus] = []routeAnswer{ok(map[string]any{"state": "idle"}), ok(map[string]any{"state": "running"}), ok(map[string]any{"state": "started", "job_id": testJobID})}
	c, srv, _ := newApisClient(t, routes)
	first, err := c.Apis.Create(context.Background(), testPage, &CreateParams{PollTimeout: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	if first.State != BuildInspecting || first.Terminal() || first.DraftID != testDraftID {
		t.Fatalf("first = %+v", first)
	}
	if srv.count(routeCreate) != 0 {
		t.Fatal("create was sent before the inspection ended")
	}
	done, err := c.Apis.Resume(context.Background(), &ResumeParams{DraftID: testDraftID})
	if err != nil || !done.Succeeded() || srv.count(routeCreate) != 1 {
		t.Fatalf("resume = %+v, %v, creates = %d", done, err, srv.count(routeCreate))
	}
	again, err := c.Apis.Resume(context.Background(), &ResumeParams{JobID: testJobID})
	if err != nil || !again.Succeeded() || srv.count(routeCreate) != 1 || srv.count(routePreview) != 1 {
		t.Fatalf("resume by job = %+v, %v", again, err)
	}
}

func TestApisPollTimeoutWhileCreatingAndWhileBuilding(t *testing.T) {
	c, _, _ := newApisClient(t, map[string][]routeAnswer{
		routePreview: {{status: 201, body: draftBody("ready", nil)}},
		routeCreate:  {{status: 202, body: map[string]any{"state": "running"}}},
		routeStatus:  {ok(map[string]any{"state": "running"})},
	})
	creating, err := c.Apis.Create(context.Background(), testPage, &CreateParams{PollTimeout: time.Nanosecond})
	if err != nil || creating.State != BuildCreating || creating.DraftID != testDraftID || creating.JobID != "" {
		t.Fatalf("creating = %+v, %v", creating, err)
	}
	c, _, _ = newApisClient(t, map[string][]routeAnswer{
		routePreview: {{status: 201, body: draftBody("ready", nil)}},
		routeCreate:  {ok(map[string]any{"state": "started", "job_id": testJobID})},
		routeJob:     {ok(jobBody("running", nil))},
	})
	building, err := c.Apis.Create(context.Background(), testPage, &CreateParams{PollTimeout: time.Nanosecond})
	if err != nil || building.State != BuildRunning || building.JobID != testJobID || building.Terminal() {
		t.Fatalf("building = %+v, %v", building, err)
	}
}

func TestApisResumeWhileCreationRunsDoesNotPost(t *testing.T) {
	c, srv, _ := newApisClient(t, map[string][]routeAnswer{
		routeDraft:  {ok(draftBody("ready", nil))},
		routeStatus: {ok(map[string]any{"state": "running"}), ok(map[string]any{"state": "started", "job_id": testJobID})},
		routeJob:    {ok(jobBody("succeeded", nil))},
		routeResult: {ok(resultBody)},
	})
	build, err := c.Apis.Resume(context.Background(), &ResumeParams{DraftID: testDraftID})
	if err != nil || build.SourceID != testSource {
		t.Fatalf("build = %+v, %v", build, err)
	}
	if srv.count(routeCreate) != 0 || srv.count(routeStatus) != 2 {
		t.Errorf("posts = %d, status reads = %d", srv.count(routeCreate), srv.count(routeStatus))
	}
}

func TestApisResumeDoesNotRetryAFailedCreation(t *testing.T) {
	c, srv, _ := newApisClient(t, map[string][]routeAnswer{
		routeDraft: {ok(draftBody("ready", map[string]any{"failure": map[string]any{"code": "catalog_create_failed"}}))},
	})
	_, err := c.Apis.Resume(context.Background(), &ResumeParams{DraftID: testDraftID})
	if !errors.Is(err, ErrBuildFailed) || srv.count(routeCreate) != 0 {
		t.Fatalf("err = %v, posts = %d", err, srv.count(routeCreate))
	}
	if _, err := c.Apis.Resume(context.Background(), nil); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("resume without a handle: %v", err)
	}
}

func TestApisNoWaitReturnsAfterThePreviewIsAccepted(t *testing.T) {
	c, srv, _ := newApisClient(t, map[string][]routeAnswer{routePreview: {{status: 202, body: draftBody("", nil)}}})
	build, err := c.Apis.Create(context.Background(), testPage, &CreateParams{NoWait: true})
	if err != nil || build.State != BuildInspecting || build.DraftID != testDraftID || srv.count(routePreview) != 1 {
		t.Fatalf("build = %+v, %v", build, err)
	}
}

func TestApisGetBuildReadsOnceAndFetchesTheResultWhenDone(t *testing.T) {
	routes := map[string][]routeAnswer{routeJob: {ok(jobBody("running", nil))}}
	c, srv, _ := newApisClient(t, routes)
	b, err := c.Apis.GetBuild(context.Background(), testJobID, nil)
	if err != nil || b.State != BuildRunning || srv.call(routeJob, 0).query != "" {
		t.Fatalf("running = %+v, %v", b, err)
	}
	if _, err := c.Apis.GetBuild(context.Background(), testJobID, &GetBuildParams{Wait: true}); err != nil || srv.call(routeJob, 1).query != "wait=30" {
		t.Errorf("wait query = %q, %v", srv.call(routeJob, 1).query, err)
	}

	routes = map[string][]routeAnswer{routeJob: {ok(jobBody("failed", map[string]any{"failure": map[string]any{"code": "x"}}))}}
	c, _, _ = newApisClient(t, routes)
	failed, err := c.Apis.GetBuild(context.Background(), testJobID, nil) // returned, not an error
	if err != nil || failed.State != BuildFailed || failed.Failure["code"] != "x" {
		t.Fatalf("failed = %+v, %v", failed, err)
	}

	routes = map[string][]routeAnswer{routeJob: {ok(jobBody("succeeded", nil))}, routeResult: {ok(resultBody)}}
	c, _, _ = newApisClient(t, routes)
	done, err := c.Apis.GetBuild(context.Background(), testJobID, nil)
	if err != nil || done.SourceID != testSource || done.Raw["result"] == nil {
		t.Fatalf("done = %+v, %v", done, err)
	}
}

func TestApisQueuePositionReachesOnProgress(t *testing.T) {
	c, _, _ := newApisClient(t, map[string][]routeAnswer{
		routePreview: {{status: 201, body: draftBody("ready", nil)}},
		routeCreate:  {{status: 202, body: map[string]any{"state": "queued", "queue_position": 3}}},
		routeStatus:  {ok(map[string]any{"state": "started", "job_id": testJobID})},
		routeJob:     {ok(jobBody("succeeded", nil))},
		routeResult:  {ok(resultBody)},
	})
	var positions []int
	_, err := c.Apis.Create(context.Background(), testPage, &CreateParams{OnProgress: func(b *Build) {
		if b.QueuePosition != nil {
			positions = append(positions, *b.QueuePosition)
		}
	}})
	if err != nil || len(positions) != 1 || positions[0] != 3 {
		t.Fatalf("positions = %v, %v", positions, err)
	}
}

func limitAnswer(retryAfter string) routeAnswer {
	return routeAnswer{status: 429, header: map[string]string{"Retry-After": retryAfter}, body: map[string]any{"detail": map[string]any{
		"code": "preview_limit", "message": "This workspace has used its previews for the hour.",
		"cause": "owner_hourly", "limit": 20, "window_seconds": 3600}}}
}

func TestApisPreviewLimitIsTyped(t *testing.T) {
	c, _, _ := newApisClient(t, map[string][]routeAnswer{routePreview: {limitAnswer("1200")}})
	_, err := c.Apis.Create(context.Background(), testPage, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || !IsPreviewLimit(err) || !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err = %v", err)
	}
	if apiErr.PreviewLimitCause() != "owner_hourly" || apiErr.PreviewLimit() != 20 || apiErr.PreviewWindowSeconds() != 3600 || apiErr.RetryAfter != 1200*time.Second {
		t.Errorf("error = %+v", apiErr)
	}
}

func TestApisScopeRequiredNamesTheMissingScopes(t *testing.T) {
	c, _, _ := newApisClient(t, map[string][]routeAnswer{routePreview: {{status: 403, body: map[string]any{"detail": map[string]any{
		"code": "api_key_scope_required", "message": "api key scope required",
		"required_scope": "discover", "required_scopes": []string{"discover", "build"}, "granted_scopes": []string{"run", "build"}}}}}})
	_, err := c.Apis.Create(context.Background(), testPage, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || !IsScopeRequired(err) || !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("err = %v", err)
	}
	if got := strings.Join(apiErr.MissingScopes(), ","); got != "discover" {
		t.Errorf("missing = %q", got)
	}
	if got := strings.Join(apiErr.RequiredScopes(), ","); got != "discover,build" {
		t.Errorf("required = %q", got)
	}
	if got := strings.Join(apiErr.GrantedScopes(), ","); got != "run,build" {
		t.Errorf("granted = %q", got)
	}
}

func TestApisMissingKeyFailsBeforeAnyRequest(t *testing.T) {
	c := New(WithAPIKey(""), WithAppURL("http://127.0.0.1:1"))
	if _, err := c.Apis.Create(context.Background(), testPage, nil); !errors.Is(err, ErrMissingAPIKey) {
		t.Errorf("err = %v", err)
	}
	if _, err := c.Apis.Create(context.Background(), "  ", nil); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("empty url: %v", err)
	}
}

func TestApisCreateManyWaitsOutThePreviewLimitAndCollectsFailures(t *testing.T) {
	second := "https://careers.example.net/jobs"
	routes := map[string][]routeAnswer{
		routePreview: {
			{status: 201, body: draftBody("ready", nil)}, // url 1
			limitAnswer("90"), // url 2 refused ...
			{status: 201, body: draftBody("unsupported", nil)}, // ... then taken
		},
		routeCreate: {ok(map[string]any{"state": "started", "job_id": testJobID})},
		routeJob:    {ok(jobBody("succeeded", nil))},
		routeResult: {ok(resultBody)},
	}
	// The retry of the 429 inside the transport must not hide the limit: 90s is above the 30s cap.
	c, srv, sleeps := newApisClient(t, routes)
	builds, err := c.Apis.CreateMany(context.Background(), []string{testPage, second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(builds) != 2 || builds[0].State != BuildSucceeded || builds[1].State != BuildFailed || builds[1].Failure == nil {
		t.Fatalf("builds = %+v", builds)
	}
	waited := false
	for _, d := range *sleeps {
		waited = waited || d == 90*time.Second
	}
	if !waited {
		t.Errorf("the Retry-After was not waited out: %v", *sleeps)
	}
	if srv.count(routePreview) != 3 {
		t.Fatalf("previews = %d", srv.count(routePreview))
	}
	for _, i := range []int{1, 2} {
		var body map[string]any
		_ = json.Unmarshal([]byte(srv.call(routePreview, i).body), &body)
		if body["url"] != second {
			t.Errorf("preview %d url = %v", i, body["url"])
		}
	}
}

func TestApisCreateManyCanRefuseToWait(t *testing.T) {
	c, _, _ := newApisClient(t, map[string][]routeAnswer{routePreview: {limitAnswer("3000")}})
	if _, err := c.Apis.CreateMany(context.Background(), []string{testPage}, &CreateManyParams{MaxLimitWait: time.Minute}); !IsPreviewLimit(err) {
		t.Errorf("MaxLimitWait: %v", err)
	}
	if _, err := c.Apis.CreateMany(context.Background(), []string{testPage}, &CreateManyParams{NoLimitWait: true}); !IsPreviewLimit(err) {
		t.Errorf("NoLimitWait: %v", err)
	}
}
