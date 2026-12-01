package cleanedweb

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Only new records, on the client: a store of the records you have already seen.
//
// The server has no "changed since" read yet, so every run still delivers (and bills) all of its
// records. A SeenStore remembers which of them you already handled, keyed by the record identity the
// API's contract declares (record_identity_path or record_identity_paths); without a declared
// identity (or when a record lacks it) the key is a stable hash of the whole record, which treats any
// changed field as a new record. Namespaces keep sources apart: one store serves many APIs (the
// namespace is the source ID, or a schedule's own name for run bookkeeping).

// SeenStore remembers which records (and runs) you have already handled. Implement it to keep them
// in your own database; NewMemorySeenStore and NewFileSeenStore are the ones this package ships.
// Stores hold keys (hashes), never record content.
type SeenStore interface {
	// Known returns which of keys the namespace already holds.
	Known(namespace string, keys []string) (map[string]bool, error)
	// Add remembers keys in the namespace.
	Add(namespace string, keys []string) error
}

// Identity values of NewRecords.Identity.
const (
	// IdentityContract: every new record was keyed by the identity the API's contract declares.
	IdentityContract = "contract"
	// IdentityHash: a hash of the whole record, so a changed field makes it new.
	IdentityHash = "hash"
	// IdentityMixed: some records were keyed by the contract identity, some by hash.
	IdentityMixed = "mixed"
)

// IdentityPathsFromContract returns the record identity paths a source version contract declares, or
// nil. The contract is Sources.VersionContract(...).Raw; the paths sit in its
// openapi["x-cleanedweb-contract"] as record_identity_paths or record_identity_path.
func IdentityPathsFromContract(contract Object) []string {
	marker := obj(obj(contract, "openapi"), "x-cleanedweb-contract")
	if marker == nil {
		marker = obj(contract, "x-cleanedweb-contract")
	}
	if marker == nil {
		return nil
	}
	if many, ok := marker["record_identity_paths"].([]any); ok && len(many) > 0 {
		paths := make([]string, 0, len(many))
		for _, p := range many {
			s, ok := p.(string)
			if !ok || s == "" {
				paths = nil
				break
			}
			paths = append(paths, s)
		}
		if paths != nil {
			return paths
		}
	}
	if one := str(marker, "record_identity_path"); one != "" {
		return []string{one}
	}
	return nil
}

func lookupPath(record Record, path string) any {
	if v, ok := record[path]; ok {
		return v
	}
	var cur any = record
	for _, part := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		if cur, ok = m[part]; !ok {
			return nil
		}
	}
	return cur
}

func canonicalJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func sha256Hex(prefix, text string) string {
	sum := sha256.Sum256([]byte(prefix + text))
	return hex.EncodeToString(sum[:])
}

// RecordKey is the identity of record and whether it came from the declared identityPaths. The key is
// the SHA-256 of the identity values (or of the whole record when no path resolves to a value), so
// keys have one size and a store never holds record content. Keys are stable across runs of this SDK.
func RecordKey(record Record, identityPaths []string) (key string, declared bool) {
	if len(identityPaths) > 0 {
		values := make([]any, 0, len(identityPaths))
		complete := true
		for _, p := range identityPaths {
			v := lookupPath(record, p)
			if v == nil || v == "" {
				complete = false
				break
			}
			values = append(values, v)
		}
		if complete {
			return sha256Hex("id:", canonicalJSON(values)), true
		}
	}
	return sha256Hex("rec:", canonicalJSON(record)), false
}

func runKey(runID string) string { return sha256Hex("key:", runID) }

// NewRecords are the records a store had not seen, with what was left out.
type NewRecords struct {
	// Records are the unseen records, in order, once each.
	Records []Record
	// SeenCount is how many records were skipped because they were seen before (or repeated in the batch).
	SeenCount int
	// Identity is IdentityContract, IdentityHash or IdentityMixed.
	Identity string
	// RunIDs are, for a schedule, the runs the records were read from.
	RunIDs []string

	store        SeenStore
	namespace    string
	runNamespace string
	pending      []string
}

// Commit remembers the records (and the runs they came from); safe to call twice. It already ran
// unless you asked not to mark them seen, so a crash between reading and handling shows them again.
func (n *NewRecords) Commit() error {
	if n == nil || n.store == nil {
		return nil
	}
	if len(n.pending) > 0 {
		if err := n.store.Add(n.namespace, n.pending); err != nil {
			return err
		}
		n.pending = nil
	}
	if len(n.RunIDs) > 0 && n.runNamespace != "" {
		keys := make([]string, len(n.RunIDs))
		for i, id := range n.RunIDs {
			keys[i] = runKey(id)
		}
		if err := n.store.Add(n.runNamespace, keys); err != nil {
			return err
		}
	}
	return nil
}

// FilterNew returns the records of records that store has not seen in namespace, in order, once each.
// With mark the new records are remembered before it returns; without it call Commit after you have
// handled them.
func FilterNew(store SeenStore, namespace string, records []Record, identityPaths []string, mark bool) (*NewRecords, error) {
	type keyed struct {
		key      string
		declared bool
		record   Record
	}
	items := make([]keyed, 0, len(records))
	keys := make([]string, 0, len(records))
	for _, r := range records {
		if r == nil {
			continue
		}
		k, d := RecordKey(r, identityPaths)
		items = append(items, keyed{k, d, r})
		keys = append(keys, k)
	}
	known, err := store.Known(namespace, keys)
	if err != nil {
		return nil, err
	}
	out := &NewRecords{store: store, namespace: namespace}
	batch := map[string]bool{}
	declared := 0
	for _, it := range items {
		if known[it.key] || batch[it.key] {
			continue
		}
		batch[it.key] = true
		out.pending = append(out.pending, it.key)
		out.Records = append(out.Records, it.record)
		if it.declared {
			declared++
		}
	}
	out.SeenCount = len(items) - len(out.Records)
	switch {
	case len(out.Records) == 0:
		out.Identity = IdentityHash
		if len(identityPaths) > 0 {
			out.Identity = IdentityContract
		}
	case declared == len(out.Records):
		out.Identity = IdentityContract
	case declared == 0:
		out.Identity = IdentityHash
	default:
		out.Identity = IdentityMixed
	}
	if mark {
		if err := out.Commit(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// MemorySeenStore keeps the seen keys in memory. It is safe for concurrent use.
type MemorySeenStore struct {
	mu   sync.Mutex
	data map[string]map[string]struct{}
}

// NewMemorySeenStore returns an empty in-memory store.
func NewMemorySeenStore() *MemorySeenStore {
	return &MemorySeenStore{data: map[string]map[string]struct{}{}}
}

// Known implements SeenStore.
func (m *MemorySeenStore) Known(namespace string, keys []string) (map[string]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return knownIn(m.data[namespace], keys), nil
}

// Add implements SeenStore.
func (m *MemorySeenStore) Add(namespace string, keys []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	addTo(m.data, namespace, keys)
	return nil
}

// Count is how many keys the namespace holds.
func (m *MemorySeenStore) Count(namespace string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.data[namespace])
}

func knownIn(have map[string]struct{}, keys []string) map[string]bool {
	out := map[string]bool{}
	for _, k := range keys {
		if _, ok := have[k]; ok {
			out[k] = true
		}
	}
	return out
}

func addTo(data map[string]map[string]struct{}, namespace string, keys []string) {
	set := data[namespace]
	if set == nil {
		set = map[string]struct{}{}
		data[namespace] = set
	}
	for _, k := range keys {
		set[k] = struct{}{}
	}
}

// FileSeenStore keeps the seen keys in one JSON file, rewritten whole and atomically (temp file,
// sync, rename). It is safe for concurrent use; two processes on one file merge what each added
// (a write by another process is read before the next lookup or write). The file is
// {"version": 1, "seen": {namespace: [key, ...]}}.
type FileSeenStore struct {
	mu    sync.Mutex
	path  string
	data  map[string]map[string]struct{}
	stamp [2]int64 // modification time (ns) and size of the file when last read or written
}

// NewFileSeenStore opens (or starts) the store at path. The file is created on the first Add.
func NewFileSeenStore(path string) (*FileSeenStore, error) {
	f := &FileSeenStore{path: path, data: map[string]map[string]struct{}{}}
	if err := f.refresh(); err != nil {
		return nil, err
	}
	return f, nil
}

// Path is the file of the store.
func (f *FileSeenStore) Path() string { return f.path }

// refresh merges in what another store object or process wrote since this one last looked.
func (f *FileSeenStore) refresh() error {
	info, err := os.Stat(f.path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	stamp := [2]int64{info.ModTime().UnixNano(), info.Size()}
	if stamp == f.stamp {
		return nil
	}
	raw, err := os.ReadFile(f.path)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		var loaded struct {
			Seen map[string][]string `json:"seen"`
		}
		if err := json.Unmarshal(raw, &loaded); err != nil || loaded.Seen == nil {
			return fmt.Errorf("cleanedweb: %s is not a seen store", f.path)
		}
		for ns, keys := range loaded.Seen {
			addTo(f.data, ns, keys)
		}
	}
	f.stamp = stamp
	return nil
}

// Known implements SeenStore.
func (f *FileSeenStore) Known(namespace string, keys []string) (map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.refresh(); err != nil {
		return nil, err
	}
	return knownIn(f.data[namespace], keys), nil
}

// Add implements SeenStore.
func (f *FileSeenStore) Add(namespace string, keys []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.refresh(); err != nil { // keep what another process added since this one looked
		return err
	}
	addTo(f.data, namespace, keys)
	return f.flush()
}

// Count is how many keys the namespace holds.
func (f *FileSeenStore) Count(namespace string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.refresh(); err != nil {
		return 0, err
	}
	return len(f.data[namespace]), nil
}

func (f *FileSeenStore) flush() error {
	seen := make(map[string][]string, len(f.data))
	for ns, set := range f.data {
		keys := make([]string, 0, len(set))
		for k := range set {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		seen[ns] = keys
	}
	payload, err := json.Marshal(map[string]any{"version": 1, "seen": seen})
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(f.path)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(abs), ".seen-*.tmp")
	if err != nil {
		return err
	}
	cleanup := func(err error) error {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		return cleanup(err)
	}
	if err := tmp.Sync(); err != nil {
		return cleanup(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), abs); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if info, err := os.Stat(abs); err == nil {
		f.stamp = [2]int64{info.ModTime().UnixNano(), info.Size()}
	}
	return nil
}
