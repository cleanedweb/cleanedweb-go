package cleanedweb

import (
	"context"
	"encoding/json"
	"net/http"
)

// SchedulesService creates and manages recurring runs of a catalog endpoint or one of your sources.
// Each due slot starts an ordinary charged run, owned by your workspace and readable with
// Runs. The creating key stands behind the schedule: it must keep the run scope.
type SchedulesService struct{ c *Client }

// Cadence periods.
const (
	EveryMinute = "minute" // every 15 minutes or more, see IntervalMinutes
	EveryHour   = "hour"
	EveryDay    = "day"
	EveryWeek   = "week"
	EveryMonth  = "month"
)

// ScheduleParams create a schedule. Give APIID and EndpointID (a catalog API) or SourceID (one of
// your own), not both.
type ScheduleParams struct {
	APIID      string
	EndpointID string
	SourceID   string
	// Version is the major of a catalog API to schedule; nil keeps the listing's current one.
	Version *int
	// Input is the API's input; every required input is given now and used for each slot.
	Input          map[string]any
	Fields         []string
	MaxItems       *int
	TimeoutSeconds *int
	// Every is EveryMinute, EveryHour, EveryDay, EveryWeek or EveryMonth.
	Every string
	// Times are times of day "HH:MM" in Timezone (default "00:00"). For EveryMinute and EveryHour, the
	// one time to count from.
	Times []string
	// Timezone is an IANA zone such as "Europe/Berlin" (default UTC): 09:00 stays 09:00 there when the
	// clocks change.
	Timezone string
	// Weekdays is for EveryWeek, or for EveryMinute and EveryHour to run on some days only: 0 Monday
	// to 6 Sunday.
	Weekdays []int
	// MonthDays is for EveryMonth: 1 to 31; 31 is the last day of every month.
	MonthDays []int
	// IntervalHours is for EveryHour: every 1, 2, 3, 4, 6, 8 or 12 hours (zero: every hour).
	IntervalHours int
	// IntervalMinutes is for EveryMinute: every 15, 20, 30 or 45 minutes (zero: every 15).
	IntervalMinutes int
	// EndsOn is the last day it runs, "YYYY-MM-DD" in Timezone.
	EndsOn string
	// AtUTC is the older UTC form of EveryHour, EveryDay and EveryWeek, instead of Times and Timezone:
	// "HH:MM" (for hourly, the minute past each hour).
	AtUTC string
	// Weekday goes with AtUTC and EveryWeek: 0 Monday to 6 Sunday (default Monday).
	Weekday *int
	// Alert checks each run: a condition {"field", "op", "value"} or changes since the previous run
	// {"on": ["new", "changed", "removed"], "fields": [...]}, each with an optional https "notify_url"
	// or "notify_email": true. The create answers the signing secret once, in Schedule.Raw.
	Alert map[string]any
	// RunNow also runs once at the next tick, not only from the next slot.
	RunNow bool
	Name   string
	// IdempotencyKey is the retry key: the same key and arguments answer the same schedule and never
	// create a second. Generated and returned in Schedule.IdempotencyKey when empty.
	IdempotencyKey string
}

// Cadence says when a schedule is due: Times in a Timezone, or the older UTC form (AtUTC, Weekday).
type Cadence struct {
	Every           string   `json:"every"`
	Timezone        string   `json:"timezone"`
	Times           []string `json:"times"`
	Weekdays        []int    `json:"weekdays"`
	MonthDays       []int    `json:"month_days"`
	IntervalHours   int      `json:"interval_hours"`
	IntervalMinutes int      `json:"interval_minutes"`
	EndsOn          string   `json:"ends_on"`
	AtUTC           string   `json:"at_utc"`
	Weekday         *int     `json:"weekday"`
}

// ScheduleChanges say what Schedules.Update changes: only the fields you set. A new time replaces the
// whole cadence, so set Every with any part of it (the fields are those of ScheduleParams).
type ScheduleChanges struct {
	Every           string
	Times           []string
	Timezone        string
	Weekdays        []int
	MonthDays       []int
	IntervalHours   int
	IntervalMinutes int
	EndsOn          string
	AtUTC           string
	Weekday         *int

	Input          map[string]any
	Fields         []string
	TimeoutSeconds *int
	MaxItems       *int
	Name           string
	Alert          map[string]any
	// RemoveMaxItems, RemoveName and RemoveAlert take that setting away.
	RemoveMaxItems bool
	RemoveName     bool
	RemoveAlert    bool
}

func (p *ScheduleChanges) body() (map[string]any, error) {
	if p == nil {
		return nil, invalidArgument("schedule changes are required")
	}
	if p.MaxItems != nil && *p.MaxItems < 1 {
		return nil, invalidArgument("MaxItems must be an integer >= 1")
	}
	if (p.RemoveMaxItems && p.MaxItems != nil) || (p.RemoveName && p.Name != "") || (p.RemoveAlert && p.Alert != nil) {
		return nil, invalidArgument("give a new value or remove it, not both")
	}
	body := map[string]any{}
	setCadence(body, &ScheduleParams{Every: p.Every, Times: p.Times, Timezone: p.Timezone, Weekdays: p.Weekdays,
		MonthDays: p.MonthDays, IntervalHours: p.IntervalHours, IntervalMinutes: p.IntervalMinutes, EndsOn: p.EndsOn,
		AtUTC: p.AtUTC, Weekday: p.Weekday})
	if len(body) > 0 && p.Every == "" {
		return nil, invalidArgument("set Every with the times the schedule runs")
	}
	if p.Input != nil {
		body["input"] = p.Input
	}
	if p.Fields != nil {
		body["fields"] = p.Fields
	}
	if p.TimeoutSeconds != nil {
		body["timeout_seconds"] = *p.TimeoutSeconds
	}
	if p.MaxItems != nil {
		body["max_items"] = *p.MaxItems
	}
	if p.Name != "" {
		body["name"] = p.Name
	}
	if p.Alert != nil {
		body["alert"] = p.Alert
	}
	for key, remove := range map[string]bool{"max_items": p.RemoveMaxItems, "name": p.RemoveName, "alert": p.RemoveAlert} {
		if remove {
			body[key] = nil
		}
	}
	if len(body) == 0 {
		return nil, invalidArgument("name at least one thing to change")
	}
	return body, nil
}

// setCadence writes the keys that say when a schedule runs. Which periods and intervals exist is the
// server's answer, so a new one needs no new release.
func setCadence(body map[string]any, p *ScheduleParams) {
	for key, value := range map[string]string{"every": p.Every, "timezone": p.Timezone, "ends_on": p.EndsOn, "at_utc": p.AtUTC} {
		if value != "" {
			body[key] = value
		}
	}
	if p.Times != nil {
		body["times"] = p.Times
	}
	for key, days := range map[string][]int{"weekdays": p.Weekdays, "month_days": p.MonthDays} {
		if days != nil {
			body[key] = days
		}
	}
	for key, interval := range map[string]int{"interval_hours": p.IntervalHours, "interval_minutes": p.IntervalMinutes} {
		if interval != 0 {
			body[key] = interval
		}
	}
	if p.Weekday != nil {
		body["weekday"] = *p.Weekday
	}
}

// Schedule is a schedule as the API answers it.
type Schedule struct {
	ScheduleID  string `json:"schedule_id"`
	Name        string `json:"name"`
	State       string `json:"state"` // "active" or "paused"
	PauseReason string `json:"pause_reason"`
	// Target is {"api_id","endpoint_id"} or {"source_id"}.
	Target              Object   `json:"target"`
	SourceID            string   `json:"source_id"`
	PinnedVersion       string   `json:"pinned_version"`
	Input               Object   `json:"input"`
	Fields              []string `json:"fields"`
	MaxItems            *int     `json:"max_items"`
	TimeoutSeconds      int      `json:"timeout_seconds"`
	Cadence             Cadence  `json:"cadence"`
	NextDueAt           string   `json:"next_due_at"`
	LastSlotAt          string   `json:"last_slot_at"`
	LastRunID           string   `json:"last_run_id"`
	LastStatus          string   `json:"last_status"`
	ConsecutiveFailures int      `json:"consecutive_failures"`
	SkippedSlots        int      `json:"skipped_slots"`
	// Attention lists "deferred", "overdue" or "previous_run_stuck".
	Attention []string `json:"attention"`
	CreatedAt string   `json:"created_at"`
	// InflightRunID is, on a pause answer, the run a ticker was already starting.
	InflightRunID string `json:"inflight_run_id"`
	// Replayed is true when the key already made this schedule (Idempotent-Replayed header).
	Replayed bool `json:"-"`
	// IdempotencyKey is the key the create call sent.
	IdempotencyKey string `json:"-"`
	Raw            Object `json:"-"`
}

// UnmarshalJSON keeps nullable fields as zero values and the whole body in Raw.
func (s *Schedule) UnmarshalJSON(data []byte) error {
	type plain Schedule
	aux := struct {
		*plain
		PauseReason   *string `json:"pause_reason"`
		Name          *string `json:"name"`
		PinnedVersion *string `json:"pinned_version"`
		SourceID      *string `json:"source_id"`
		NextDueAt     *string `json:"next_due_at"`
		LastSlotAt    *string `json:"last_slot_at"`
		LastRunID     *string `json:"last_run_id"`
		LastStatus    *string `json:"last_status"`
		InflightRunID *string `json:"inflight_run_id"`
	}{plain: (*plain)(s)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	set := func(dst *string, src *string) {
		if src != nil {
			*dst = *src
		}
	}
	set(&s.PauseReason, aux.PauseReason)
	set(&s.Name, aux.Name)
	set(&s.PinnedVersion, aux.PinnedVersion)
	set(&s.SourceID, aux.SourceID)
	set(&s.NextDueAt, aux.NextDueAt)
	set(&s.LastSlotAt, aux.LastSlotAt)
	set(&s.LastRunID, aux.LastRunID)
	set(&s.LastStatus, aux.LastStatus)
	set(&s.InflightRunID, aux.InflightRunID)
	_ = decodeNumbers(data, &s.Raw)
	if replayed, ok := s.Raw["replayed"].(bool); ok && replayed {
		s.Replayed = true
	}
	return nil
}

// ScheduleList is the answer of Schedules.List.
type ScheduleList struct {
	Schedules []Schedule `json:"schedules"`
	// Limit is the most schedules a workspace holds.
	Limit int `json:"limit"`
}

// ScheduleDeleted is the answer of Schedules.Delete.
type ScheduleDeleted struct {
	ScheduleID string `json:"schedule_id"`
	Deleted    bool   `json:"deleted"`
	// InflightRunID is the run a ticker was already starting, if any.
	InflightRunID string `json:"-"`
}

func (p *ScheduleParams) body() (map[string]any, error) {
	if p == nil {
		return nil, invalidArgument("schedule parameters are required")
	}
	if p.MaxItems != nil && *p.MaxItems < 1 {
		return nil, invalidArgument("MaxItems must be an integer >= 1")
	}
	hasCatalog := p.APIID != "" || p.EndpointID != ""
	if (p.SourceID != "") == hasCatalog || (hasCatalog && (p.APIID == "" || p.EndpointID == "")) {
		return nil, invalidArgument("give APIID and EndpointID, or SourceID, not both")
	}
	if p.Every == "" {
		return nil, invalidArgument("Every must be minute, hour, day, week or month")
	}
	body := map[string]any{}
	setCadence(body, p)
	set := func(k string, v string) {
		if v != "" {
			body[k] = v
		}
	}
	set("api_id", p.APIID)
	set("endpoint_id", p.EndpointID)
	set("source_id", p.SourceID)
	set("name", p.Name)
	if p.Input != nil {
		body["input"] = p.Input
	}
	if p.Fields != nil {
		body["fields"] = p.Fields
	}
	if p.Version != nil {
		body["version"] = *p.Version
	}
	if p.MaxItems != nil {
		body["max_items"] = *p.MaxItems
	}
	if p.TimeoutSeconds != nil {
		body["timeout_seconds"] = *p.TimeoutSeconds
	}
	if p.Alert != nil {
		body["alert"] = p.Alert
	}
	if p.RunNow {
		body["run_now"] = true
	}
	return body, nil
}

const schedulesPath = "/v1/schedules"

// Create creates a schedule (run scope). The retry key goes in the Idempotency-Key header: a
// retry with the same key and arguments answers the same schedule (Schedule.Replayed) and never
// makes a second one. Another request under the same key is an idempotency conflict. A deleted
// schedule is never revived by a retry.
func (s *SchedulesService) Create(ctx context.Context, p *ScheduleParams) (*Schedule, error) {
	body, err := p.body()
	if err != nil {
		return nil, err
	}
	key, err := keyOrNew(p.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	resp, err := s.c.do(ctx, &request{method: http.MethodPost, url: s.c.url(schedulesPath), body: body, auth: true, key: key})
	if err != nil {
		return nil, err
	}
	sch, err := decodeSchedule(resp.body)
	if err != nil {
		return nil, err
	}
	sch.IdempotencyKey = key
	if resp.header.Get("Idempotent-Replayed") == "true" {
		sch.Replayed = true
	}
	return sch, nil
}

func decodeSchedule(body []byte) (*Schedule, error) {
	var sch Schedule
	if err := decodeJSON(body, &sch); err != nil {
		return nil, err
	}
	return &sch, nil
}

// List reads the schedules of your workspace, paused ones included (read scope).
func (s *SchedulesService) List(ctx context.Context) (*ScheduleList, error) {
	resp, err := s.c.do(ctx, &request{method: http.MethodGet, url: s.c.url(schedulesPath), auth: true})
	if err != nil {
		return nil, err
	}
	var out ScheduleList
	if err := decodeJSON(resp.body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Get reads one schedule (read scope).
func (s *SchedulesService) Get(ctx context.Context, scheduleID string) (*Schedule, error) {
	return s.read(ctx, http.MethodGet, schedulesPath+"/"+seg(scheduleID))
}

// Update changes when a schedule runs or what it sends (run scope), keeping its id, history and state.
// A paused schedule stays paused.
func (s *SchedulesService) Update(ctx context.Context, scheduleID string, p *ScheduleChanges) (*Schedule, error) {
	body, err := p.body()
	if err != nil {
		return nil, err
	}
	resp, err := s.c.do(ctx, &request{method: http.MethodPost, url: s.c.url(schedulesPath + "/" + seg(scheduleID)), body: body, auth: true})
	if err != nil {
		return nil, err
	}
	return decodeSchedule(resp.body)
}

// Pause pauses a schedule (run scope): no slot starts after this answer, except one a ticker was
// already starting (Schedule.InflightRunID).
func (s *SchedulesService) Pause(ctx context.Context, scheduleID string) (*Schedule, error) {
	return s.read(ctx, http.MethodPost, schedulesPath+"/"+seg(scheduleID)+"/pause")
}

// Resume resumes a paused schedule from now (run scope). Slots missed while paused are counted in
// SkippedSlots. Only a paused schedule can be resumed.
func (s *SchedulesService) Resume(ctx context.Context, scheduleID string) (*Schedule, error) {
	return s.read(ctx, http.MethodPost, schedulesPath+"/"+seg(scheduleID)+"/resume")
}

// Delete deletes a schedule for good (run scope).
func (s *SchedulesService) Delete(ctx context.Context, scheduleID string) (*ScheduleDeleted, error) {
	resp, err := s.c.do(ctx, &request{method: http.MethodDelete, url: s.c.url(schedulesPath + "/" + seg(scheduleID)), auth: true})
	if err != nil {
		return nil, err
	}
	var raw struct {
		ScheduleDeleted
		Inflight *string `json:"inflight_run_id"`
	}
	if err := decodeJSON(resp.body, &raw); err != nil {
		return nil, err
	}
	out := raw.ScheduleDeleted
	if raw.Inflight != nil {
		out.InflightRunID = *raw.Inflight
	}
	return &out, nil
}

func (s *SchedulesService) read(ctx context.Context, method, path string) (*Schedule, error) {
	resp, err := s.c.do(ctx, &request{method: method, url: s.c.url(path), auth: true})
	if err != nil {
		return nil, err
	}
	return decodeSchedule(resp.body)
}

// NewRecordsParams are the options of Schedules.NewRecords.
type NewRecordsParams struct {
	// NoMark leaves the records unmarked until you call Commit on the result.
	NoMark bool
	// MaxRuns reads at most the newest this many unread runs (zero: every unread run).
	MaxRuns int
	// FullScan reads every finished run instead of stopping at the first one already handled (for a
	// run that finished after a newer one was read).
	FullScan bool
}

func scheduleSource(sch *Schedule) (string, error) {
	if sch.SourceID == "" {
		return "", &APIError{Kind: KindAPIStatus, StatusCode: http.StatusOK, Message: "schedule " + sch.ScheduleID + " names no source_id to read runs of"}
	}
	return sch.SourceID, nil
}

// Runs lists the runs of the schedule's source, newest first (status filters them when not empty).
// The server has no per-schedule list, so manual runs of the same source are included;
// Schedule.LastRunID names the latest slot.
func (s *SchedulesService) Runs(ctx context.Context, scheduleID string, status RunStatus) (*Iterator[Run], error) {
	sch, err := s.Get(ctx, scheduleID)
	if err != nil {
		return nil, err
	}
	sourceID, err := scheduleSource(sch)
	if err != nil {
		return nil, err
	}
	return s.c.Runs.Iter(&RunListParams{SourceID: sourceID, Status: status}), nil
}

// NewRecords returns the records of the schedule's finished runs that store has not seen, oldest run
// first.
//
// It reads the runs newer than the last one a previous call handled (every finished run the first
// time, or the newest MaxRuns) and returns only unseen records. Every record the runs delivered was
// still charged: this saves your processing, not the bill. Identity is the record identity the source
// contract declares, else a hash of the whole record (see SeenStore). The scan stops at the first run
// already handled unless FullScan is set. With NoMark call Commit on the result once handled.
func (s *SchedulesService) NewRecords(ctx context.Context, scheduleID string, store SeenStore, p *NewRecordsParams) (*NewRecords, error) {
	var np NewRecordsParams
	if p != nil {
		np = *p
	}
	sch, err := s.Get(ctx, scheduleID)
	if err != nil {
		return nil, err
	}
	sourceID, err := scheduleSource(sch)
	if err != nil {
		return nil, err
	}
	runNS := "schedule:" + scheduleID
	var unread []Run
	it := s.c.Runs.Iter(&RunListParams{SourceID: sourceID, Status: RunFinished})
scan:
	for it.Next(ctx) {
		run := it.Value()
		known, err := store.Known(runNS, []string{runKey(run.RunID)})
		if err != nil {
			return nil, err
		}
		if known[runKey(run.RunID)] {
			if np.FullScan {
				continue
			}
			break scan
		}
		unread = append(unread, run)
		if np.MaxRuns > 0 && len(unread) >= np.MaxRuns {
			break scan
		}
	}
	if err := it.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(unread)-1; i < j; i, j = i+1, j-1 { // oldest run first
		unread[i], unread[j] = unread[j], unread[i]
	}
	var records []Record
	runIDs := make([]string, 0, len(unread))
	for _, run := range unread {
		items, err := s.c.Runs.Items(run.RunID, nil).All(ctx)
		if err != nil {
			return nil, err
		}
		records = append(records, items...)
		runIDs = append(runIDs, run.RunID)
	}
	var paths []string
	if len(unread) > 0 {
		if paths, err = s.c.Sources.IdentityPaths(ctx, sourceID, unread[len(unread)-1].DefinitionVersion); err != nil {
			return nil, err
		}
	}
	result, err := FilterNew(store, sourceID, records, paths, false)
	if err != nil {
		return nil, err
	}
	result.RunIDs, result.runNamespace = runIDs, runNS
	if !np.NoMark {
		if err := result.Commit(); err != nil {
			return nil, err
		}
	}
	return result, nil
}
