package cleanedweb

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestIdentityPathsComeFromTheContractMarker(t *testing.T) {
	one := Object{"openapi": Object{"x-cleanedweb-contract": Object{"record_identity_path": "url"}}}
	many := Object{"openapi": Object{"x-cleanedweb-contract": Object{"record_identity_paths": []any{"a", "b.c"}, "record_identity_path": "url"}}}
	top := Object{"x-cleanedweb-contract": Object{"record_identity_path": "id"}}
	for name, tc := range map[string]struct {
		in   Object
		want string
	}{"one": {one, "url"}, "many wins": {many, "a,b.c"}, "top level": {top, "id"}, "none": {Object{"openapi": Object{}}, ""}, "nil": {nil, ""}} {
		if got := strings.Join(IdentityPathsFromContract(tc.in), ","); got != tc.want {
			t.Errorf("%s: paths = %q, want %q", name, got, tc.want)
		}
	}
}

func TestRecordKeyUsesDeclaredIdentityElseAWholeRecordHash(t *testing.T) {
	a := Record{"url": "https://x/1", "title": "A", "meta": Object{"id": "m1"}}
	b := Record{"url": "https://x/1", "title": "changed", "meta": Object{"id": "m1"}}
	ka, da := RecordKey(a, []string{"url"})
	kb, db := RecordKey(b, []string{"url"})
	if ka != kb || !da || !db {
		t.Errorf("same identity, changed field: %s %s %v %v", ka, kb, da, db)
	}
	if k, d := RecordKey(a, []string{"meta.id"}); !d || k == ka { // a dotted path reaches into objects
		t.Errorf("dotted path: %s %v", k, d)
	}
	ha, dha := RecordKey(a, nil)
	hb, _ := RecordKey(b, nil)
	if dha || ha == hb {
		t.Errorf("hash fallback: declared %v, equal %v", dha, ha == hb)
	}
	if k, d := RecordKey(Record{"title": "A"}, []string{"url"}); d || k == "" { // a record without the identity falls back to the hash
		t.Errorf("missing identity: %s %v", k, d)
	}
	if k, d := RecordKey(Record{"url": ""}, []string{"url"}); d || k == "" {
		t.Errorf("empty identity: %s %v", k, d)
	}
	if len(ka) != 64 {
		t.Errorf("key = %q", ka)
	}
}

func TestFilterNewDedupesWithinABatchAndAcrossNamespaces(t *testing.T) {
	store := NewMemorySeenStore()
	recs := []Record{{"id": 1}, {"id": 2}, {"id": 1}}
	first, err := FilterNew(store, "src_a", recs, []string{"id"}, true)
	if err != nil || len(first.Records) != 2 || first.SeenCount != 1 || first.Identity != IdentityContract {
		t.Fatalf("first = %+v, %v", first, err)
	}
	again, _ := FilterNew(store, "src_a", recs, []string{"id"}, true)
	if len(again.Records) != 0 || again.SeenCount != 3 || again.Identity != IdentityContract {
		t.Errorf("again = %+v", again)
	}
	other, _ := FilterNew(store, "src_b", recs, []string{"id"}, true)
	if len(other.Records) != 2 {
		t.Errorf("another namespace is independent: %+v", other)
	}
	if store.Count("src_a") != 2 {
		t.Errorf("count = %d", store.Count("src_a"))
	}
}

func TestFilterNewReportsMixedAndHashIdentity(t *testing.T) {
	store := NewMemorySeenStore()
	mixed, _ := FilterNew(store, "s", []Record{{"id": 1}, {"title": "no id"}}, []string{"id"}, true)
	if mixed.Identity != IdentityMixed || len(mixed.Records) != 2 {
		t.Errorf("mixed = %+v", mixed)
	}
	hashed, _ := FilterNew(NewMemorySeenStore(), "s", []Record{{"a": 1}}, nil, true)
	if hashed.Identity != IdentityHash {
		t.Errorf("hash = %+v", hashed)
	}
}

func TestFilterNewWithoutMarkNeedsCommit(t *testing.T) {
	store := NewMemorySeenStore()
	recs := []Record{{"id": 1}}
	first, _ := FilterNew(store, "s", recs, []string{"id"}, false)
	if len(first.Records) != 1 {
		t.Fatal(first)
	}
	if again, _ := FilterNew(store, "s", recs, []string{"id"}, false); len(again.Records) != 1 { // a crash before Commit shows them again
		t.Errorf("unmarked records were lost: %+v", again)
	}
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := first.Commit(); err != nil { // safe twice
		t.Fatal(err)
	}
	if again, _ := FilterNew(store, "s", recs, []string{"id"}, true); len(again.Records) != 0 {
		t.Errorf("committed records came back: %+v", again)
	}
}

func TestFileSeenStorePersistsAndMergesAnotherWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seen.json")
	a, err := NewFileSeenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := FilterNew(a, "s", []Record{{"id": 1}}, []string{"id"}, true); err != nil {
		t.Fatal(err)
	}
	b, err := NewFileSeenStore(path) // a second object (or process) on the same file
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := FilterNew(b, "s", []Record{{"id": 1}}, []string{"id"}, true); len(again.Records) != 0 {
		t.Errorf("a reopened store forgot: %+v", again)
	}
	if _, err := FilterNew(b, "s", []Record{{"id": 2}}, []string{"id"}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := FilterNew(a, "s", []Record{{"id": 3}}, []string{"id"}, true); err != nil { // a keeps what b added
		t.Fatal(err)
	}
	c, _ := NewFileSeenStore(path)
	if n, _ := c.Count("s"); n != 3 {
		t.Errorf("merged count = %d, want 3", n)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("a temp file was left behind: %v", entries)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), `"version":1`) || !strings.Contains(string(raw), `"seen":{"s":[`) {
		t.Errorf("file = %s", raw)
	}
}

func TestFileSeenStoreRefusesAFileThatIsNotAStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.json")
	if err := os.WriteFile(path, []byte(`["not","a","store"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileSeenStore(path); err == nil {
		t.Error("a foreign file was accepted")
	}
	empty := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileSeenStore(empty); err != nil {
		t.Errorf("an empty file is a new store: %v", err)
	}
}

const (
	seenSource  = "src_seen00000000000000000000"
	seenVersion = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
)

func finishedRunBody(records ...map[string]any) map[string]any {
	recs := make([]any, len(records))
	for i, r := range records {
		recs[i] = r
	}
	return map[string]any{"records": recs, "summary": map[string]any{"status": "completed", "within_scope_passed": true},
		"metadata": map[string]any{"definition_version": seenVersion},
		"run":      map[string]any{"run_id": "run_1", "status": "finished", "definition_version": seenVersion}}
}

func seenContractBody() map[string]any {
	return map[string]any{"source_id": seenSource, "definition_version": seenVersion,
		"openapi": map[string]any{"x-cleanedweb-contract": map[string]any{"record_identity_path": "url"}}}
}

func TestSourcesRunNewOnlyAcrossTwoRuns(t *testing.T) {
	var mu sync.Mutex
	runs, contracts := 0, 0
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/contract"):
			contracts++
			writeJSON(w, 200, seenContractBody())
		case strings.HasSuffix(r.URL.Path, "/run"):
			runs++
			if runs == 1 {
				writeJSON(w, 200, finishedRunBody(map[string]any{"url": "u1", "title": "A"}, map[string]any{"url": "u2", "title": "B"}))
				return
			}
			writeJSON(w, 200, finishedRunBody(map[string]any{"url": "u2", "title": "B renamed"}, map[string]any{"url": "u3", "title": "C"}))
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	})
	store := NewMemorySeenStore()
	first, err := c.Sources.Run(context.Background(), seenSource, &SourceRunParams{NewOnly: store})
	if err != nil || len(first.Records) != 2 || len(first.NewRecords.Records) != 2 || first.NewRecords.Identity != IdentityContract {
		t.Fatalf("first = %+v, %v", first.NewRecords, err)
	}
	second, err := c.Sources.Run(context.Background(), seenSource, &SourceRunParams{NewOnly: store})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Records) != 2 || len(second.NewRecords.Records) != 1 || second.NewRecords.Records[0]["url"] != "u3" || second.NewRecords.SeenCount != 1 {
		t.Errorf("second = %+v", second.NewRecords)
	}
	if contracts != 1 { // the contract is read once per client and version
		t.Errorf("contract reads = %d", contracts)
	}
}

func TestSourcesRunWithoutNewOnlyHasNoNewRecords(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, finishedRunBody(map[string]any{"url": "u1"}))
	})
	res, err := c.Sources.Run(context.Background(), seenSource, nil)
	if err != nil || res.NewRecords != nil {
		t.Errorf("res = %+v, %v", res.NewRecords, err)
	}
}

func TestSourcesRunNewOnlyNeedsAFinishedRun(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { t.Error("a request was sent") })
	_, err := c.Sources.Run(context.Background(), seenSource, &SourceRunParams{NewOnly: NewMemorySeenStore(), NoWait: true})
	if !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("err = %v", err)
	}
}

func TestSourcesRunNewOnlyFallsBackToAHashWhenTheContractIsNotReadableButNotOnAServerError(t *testing.T) {
	status := 403
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/contract") {
			writeJSON(w, status, map[string]any{"detail": map[string]any{"code": "api_key_scope_required"}})
			return
		}
		writeJSON(w, 200, finishedRunBody(map[string]any{"url": "u1"}))
	}, WithMaxRetries(0))
	res, err := c.Sources.Run(context.Background(), seenSource, &SourceRunParams{NewOnly: NewMemorySeenStore()})
	if err != nil || res.NewRecords.Identity != IdentityHash || len(res.NewRecords.Records) != 1 {
		t.Fatalf("403: %+v, %v", res.NewRecords, err)
	}
	status = 500 // a 5xx must not silently change the keys: the finished run comes back with the error
	res, err = c.Sources.Run(context.Background(), seenSource, &SourceRunParams{NewOnly: NewMemorySeenStore()})
	if err == nil || res == nil || len(res.Records) != 1 || res.NewRecords != nil {
		t.Errorf("500: %+v, %v", res, err)
	}
}

func TestSchedulesNewRecordsReadsEachRunOnce(t *testing.T) {
	var mu sync.Mutex
	itemReads := map[string]int{}
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/v1/schedules/sch_1":
			writeJSON(w, 200, map[string]any{"schedule_id": "sch_1", "source_id": seenSource, "state": "active"})
		case r.URL.Path == "/v1/runs":
			if r.URL.Query().Get("source_id") != seenSource || r.URL.Query().Get("status") != "finished" {
				t.Errorf("run list query = %s", r.URL.RawQuery)
			}
			writeJSON(w, 200, map[string]any{"runs": []any{
				map[string]any{"run_id": "run_2", "status": "finished", "definition_version": seenVersion},
				map[string]any{"run_id": "run_1", "status": "finished", "definition_version": seenVersion}}, "next_cursor": nil})
		case strings.HasSuffix(r.URL.Path, "/items"):
			id := strings.Split(r.URL.Path, "/")[3]
			itemReads[id]++
			items := map[string][]any{"run_1": {map[string]any{"url": "u1"}, map[string]any{"url": "u2"}}, "run_2": {map[string]any{"url": "u2"}, map[string]any{"url": "u3"}}}[id]
			writeJSON(w, 200, map[string]any{"items": items, "next_cursor": nil})
		case strings.HasSuffix(r.URL.Path, "/contract"):
			writeJSON(w, 200, seenContractBody())
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	})
	store := NewMemorySeenStore()
	first, err := c.Schedules.NewRecords(context.Background(), "sch_1", store, nil)
	if err != nil {
		t.Fatal(err)
	}
	var urls []string
	for _, r := range first.Records {
		urls = append(urls, r["url"].(string))
	}
	if strings.Join(urls, ",") != "u1,u2,u3" || first.SeenCount != 1 || strings.Join(first.RunIDs, ",") != "run_1,run_2" || first.Identity != IdentityContract {
		t.Errorf("first = %v seen %d runs %v identity %s", urls, first.SeenCount, first.RunIDs, first.Identity)
	}
	again, err := c.Schedules.NewRecords(context.Background(), "sch_1", store, nil)
	if err != nil || len(again.Records) != 0 || len(again.RunIDs) != 0 {
		t.Errorf("again = %+v, %v", again, err)
	}
	if itemReads["run_1"] != 1 || itemReads["run_2"] != 1 {
		t.Errorf("runs were read again: %v", itemReads)
	}
	// FullScan reads every finished run again, but the records are all seen.
	full, err := c.Schedules.NewRecords(context.Background(), "sch_1", store, &NewRecordsParams{FullScan: true})
	if err != nil || len(full.Records) != 0 {
		t.Errorf("full = %+v, %v", full, err)
	}
}

func TestSchedulesNewRecordsWithoutMarkNeedsCommit(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/schedules/sch_1":
			writeJSON(w, 200, map[string]any{"schedule_id": "sch_1", "source_id": seenSource})
		case r.URL.Path == "/v1/runs":
			writeJSON(w, 200, map[string]any{"runs": []any{map[string]any{"run_id": "run_1", "status": "finished"}}, "next_cursor": nil})
		case strings.HasSuffix(r.URL.Path, "/items"):
			writeJSON(w, 200, map[string]any{"items": []any{map[string]any{"n": 1}}, "next_cursor": nil})
		}
	})
	store := NewMemorySeenStore()
	first, err := c.Schedules.NewRecords(context.Background(), "sch_1", store, &NewRecordsParams{NoMark: true})
	if err != nil || len(first.Records) != 1 {
		t.Fatalf("first = %+v, %v", first, err)
	}
	if again, _ := c.Schedules.NewRecords(context.Background(), "sch_1", store, &NewRecordsParams{NoMark: true}); len(again.Records) != 1 {
		t.Errorf("unmarked run was lost: %+v", again)
	}
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}
	if done, _ := c.Schedules.NewRecords(context.Background(), "sch_1", store, nil); len(done.Records) != 0 || len(done.RunIDs) != 0 {
		t.Errorf("committed run came back: %+v", done)
	}
}

func TestSchedulesRunsListsTheSourcesRuns(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/schedules/sch_1" {
			writeJSON(w, 200, map[string]any{"schedule_id": "sch_1", "source_id": seenSource})
			return
		}
		if r.URL.Query().Get("source_id") != seenSource {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		writeJSON(w, 200, map[string]any{"runs": []any{map[string]any{"run_id": "run_9"}}, "next_cursor": nil})
	})
	it, err := c.Schedules.Runs(context.Background(), "sch_1", "")
	if err != nil {
		t.Fatal(err)
	}
	runs, err := it.All(context.Background())
	if err != nil || len(runs) != 1 || runs[0].RunID != "run_9" {
		t.Errorf("runs = %+v, %v", runs, err)
	}
}
