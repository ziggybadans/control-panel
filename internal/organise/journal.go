package organise

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// Journal record types.
const (
	recImport  = "import"  // plan imported
	recBegin   = "begin"   // an op run starts (mode run | undo | recover)
	recDo      = "do"      // about to perform a step (fsync'd first)
	recDid     = "did"     // the step happened
	recFail    = "fail"    // the step failed
	recEnd     = "end"     // the run finished with State
	recRefused = "refused" // an op was refused before touching anything
	recResolve = "resolve" // the user marked a stuck op as sorted by hand
)

// Record is one journal line.
type Record struct {
	Seq  int64   `json:"seq"`
	TS   int64   `json:"ts"` // unix ms
	Type string  `json:"type"`
	Op   string  `json:"op,omitempty"`
	Run  string  `json:"run,omitempty"`
	Mode string  `json:"mode,omitempty"`
	Prev OpState `json:"prev,omitempty"`
	N    int     `json:"n,omitempty"`
	Step *Step   `json:"step,omitempty"`
	// Steps (begin records) is everything the run means to do, so recovery
	// knows every drive an op spans, even ones it never reached.
	Steps []Step  `json:"steps,omitempty"`
	Undo  bool    `json:"undo,omitempty"` // the step reverses an earlier one in the same run
	State OpState `json:"state,omitempty"`
	Msg   string  `json:"msg,omitempty"`
	By    string  `json:"by,omitempty"`
}

// Journal is an append-only JSONL file. Records that must survive a crash
// (a step about to happen, a run's outcome) are fsync'd before the write
// returns.
type Journal struct {
	mu   sync.Mutex
	path string
	f    *os.File
	seq  int64
	size int64 // length of the file up to the last complete record
	// broken is set after a failed write: the file is cut back to its last
	// complete record and nothing more is appended, so a damaged line can
	// never end up in the middle of the journal.
	broken error
}

// openJournal reads the existing records and opens the file for appending.
// A torn last line (the panel died mid-write) is cut off: the record never
// completed, so whatever it described was never acted on.
func openJournal(path string) (*Journal, []Record, error) {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, nil, err
	}
	if n := len(data); n > 0 && data[n-1] != '\n' {
		cut := bytes.LastIndexByte(data, '\n') + 1
		if err := os.Truncate(path, int64(cut)); err != nil {
			return nil, nil, fmt.Errorf("trim torn journal line: %w", err)
		}
		data = data[:cut]
	}
	var recs []Record
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	line := 0
	for sc.Scan() {
		line++
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var r Record
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return nil, nil, fmt.Errorf("journal %s line %d is damaged: %w", path, line, err)
		}
		recs = append(recs, r)
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, err
	}
	j := &Journal{path: path, f: f, size: int64(len(data))}
	if len(recs) > 0 {
		j.seq = recs[len(recs)-1].Seq
	}
	return j, recs, nil
}

// append writes r (stamping Seq and TS). With durable set, the record is on
// disk before append returns.
func (j *Journal) append(r Record, durable bool) (Record, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.broken != nil {
		return r, fmt.Errorf("journal unusable after an earlier write error: %w", j.broken)
	}
	j.seq++
	r.Seq = j.seq
	if r.TS == 0 {
		r.TS = time.Now().UnixMilli()
	}
	b, err := json.Marshal(r)
	if err != nil {
		return r, err
	}
	line := append(b, '\n')
	if n, err := j.f.Write(line); err != nil || n != len(line) {
		if err == nil {
			err = io.ErrShortWrite
		}
		_ = j.f.Truncate(j.size)
		j.broken = err
		return r, fmt.Errorf("write journal: %w", err)
	}
	j.size += int64(len(line))
	if durable {
		if err := j.f.Sync(); err != nil {
			j.broken = err
			return r, fmt.Errorf("sync journal: %w", err)
		}
	}
	return r, nil
}

// err reports a write error that made the journal unusable.
func (j *Journal) err() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.broken
}

func (j *Journal) sync() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.f.Sync()
}

func (j *Journal) close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.f.Close()
}

// tail returns up to limit records, newest first, skipping offset.
func (j *Journal) tail(offset, limit int) ([]Record, int, error) {
	j.mu.Lock()
	f, err := os.Open(j.path)
	j.mu.Unlock()
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	const keep = 20000
	ring := make([]Record, 0, 1024)
	total := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		var r Record
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			continue
		}
		total++
		ring = append(ring, r)
		if len(ring) > keep {
			ring = ring[len(ring)-keep:]
		}
	}
	if err := sc.Err(); err != nil && err != io.EOF {
		return nil, 0, err
	}
	for i, k := 0, len(ring)-1; i < k; i, k = i+1, k-1 {
		ring[i], ring[k] = ring[k], ring[i]
	}
	if offset >= len(ring) {
		return []Record{}, total, nil
	}
	end := min(offset+limit, len(ring))
	return ring[offset:end], total, nil
}
