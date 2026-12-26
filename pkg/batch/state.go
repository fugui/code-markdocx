package batch

import (
	"encoding/json"
	"os"
	"sync"
	"time"

	"code-markdocx/pkg/pathutil"
)

const (
	StatePending = "pending"
	StateDone    = "done"
	StateFailed  = "failed"
	StateSkipped = "skipped"
)

// RowState records persistent resume state for a single manifest row.
type RowState struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	Output       string `json:"output,omitempty"`
	Error        string `json:"error,omitempty"`
	Attempts     int    `json:"attempts"`
	SourceSHA256 string `json:"source_sha256,omitempty"`
	ConvertedAt  string `json:"converted_at,omitempty"`
	UpdatedAt    string `json:"updated_at,omitempty"`
}

type statePayload struct {
	Version int                  `json:"version"`
	Rows    map[string]*RowState `json:"rows"`
}

// StateStore manages concurrent, atomically persisted batch-state.json files.
type StateStore struct {
	path string
	mu   sync.Mutex
	data statePayload
}

func OpenStateStore(path string) (*StateStore, error) {
	s := &StateStore{
		path: path,
		data: statePayload{
			Version: 1,
			Rows:    make(map[string]*RowState),
		},
	}
	if path == "" {
		return s, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	var loaded statePayload
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return nil, err
	}
	if loaded.Rows == nil {
		loaded.Rows = make(map[string]*RowState)
	}
	s.data = loaded
	return s, nil
}

func (s *StateStore) Get(id string) (RowState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.data.Rows[id]
	if !ok || st == nil {
		return RowState{}, false
	}
	return *st, true
}

func (s *StateStore) Set(st RowState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := st
	cp.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	s.data.Rows[st.ID] = &cp
	if s.path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	return pathutil.WriteFileAtomic(s.path, raw, 0644)
}
