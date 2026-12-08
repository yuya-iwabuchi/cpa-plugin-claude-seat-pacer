package quota

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/yuya-iwabuchi/cpa-plugin-claude-seat-pacer/internal/model"
)

// historyFileVersion is the format of the history file; a file of another
// version is ignored rather than misread.
const historyFileVersion = 1

// ErrHistoryVersion reports a history file of a newer format than this build
// writes. LoadHistory leaves such a file where it is, since the build that
// wrote it can still read it.
var ErrHistoryVersion = errors.New("history file is of a newer version than this build reads")

// CorruptHistoryError reports a history file that did not parse, or named no
// format any build writes, and has been renamed to Aside. The path it was read
// from is free again, so the next save starts a fresh file there.
type CorruptHistoryError struct {
	Aside string
	Err   error
}

func (e *CorruptHistoryError) Error() string {
	return "history file is unreadable and was moved to " + e.Aside + ": " + e.Err.Error()
}

func (e *CorruptHistoryError) Unwrap() error { return e.Err }

// historyFile is the on-disk form of every credential's recorded utilization.
// It carries credential ids, which are file names or account addresses,
// utilization fractions, the spans in which the provider refused each window
// with what ended each, each credential's last reading, and when the plugin
// saw each credential's current login made with a digest of its device id:
// nothing else, and no token.
type historyFile struct {
	Version int `json:"version"`
	// Auths is keyed by credential id. The JSON key is "seats", the name the
	// format shipped with.
	Auths map[string][]model.WindowHistory `json:"seats"`
	// Readings is each credential's last reading, keyed by credential id. A
	// build that does not know the key ignores it.
	Readings map[string]savedReading `json:"readings,omitempty"`
	// Logins is when the plugin saw each credential's current login made,
	// keyed by credential id. A build that does not know the key ignores it.
	Logins map[string]time.Time `json:"logins,omitempty"`
	// LoginDevices is the digest of the device id each of those logins left
	// in its file, keyed by credential id.
	LoginDevices map[string]string `json:"login_devices,omitempty"`
}

// savedReading is a credential's last reading as the history file holds it.
type savedReading struct {
	ObservedAt time.Time      `json:"observed_at"`
	Source     string         `json:"source,omitempty"`
	Windows    []model.Window `json:"windows"`
	// Read lists the windows the latest usage read reporting a 5-hour or
	// weekly window carried.
	Read []savedKey `json:"read,omitempty"`
}

// savedKey names a window as the history file holds it.
type savedKey struct {
	Kind  model.WindowKind `json:"kind"`
	Scope string           `json:"scope,omitempty"`
}

// exportReadings copies every credential's last reading, pending ones
// included. A reading with a utilization JSON cannot carry is left out rather
// than failing the whole file.
func (s *Store) exportReadings() map[string]savedReading {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make(map[string]savedReading, len(s.entries)+len(s.pending))
	add := func(id string, e *entry) {
		if e.snap.ObservedAt.IsZero() || len(e.snap.Windows) == 0 {
			return
		}
		for _, w := range e.snap.Windows {
			if math.IsNaN(w.Utilization) || math.IsInf(w.Utilization, 0) {
				return
			}
		}
		r := savedReading{ObservedAt: e.snap.ObservedAt, Source: e.snap.Source, Windows: slices.Clone(e.snap.Windows)}
		for _, key := range e.read {
			r.Read = append(r.Read, savedKey{Kind: key.kind, Scope: key.scope})
		}
		out[id] = r
	}
	for id, e := range s.pending {
		add(id, e)
	}
	for id, e := range s.entries {
		add(id, e)
	}
	return out
}

// importReadings holds saved readings as pending, for Restore to make live
// once the host lists their credentials. A credential with an entry already
// has a newer reading, and a pending reading newer than the saved one stands.
// A reading stamped after now was taken under a clock since set back: its
// windows would read as seen after every fresh reading until the clock caught
// up, so it is dropped.
func (s *Store) importReadings(saved map[string]savedReading, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for id, r := range saved {
		if id == "" || r.ObservedAt.IsZero() || r.ObservedAt.After(now) || len(r.Windows) == 0 {
			continue
		}
		if _, live := s.entries[id]; live {
			continue
		}
		p := s.pending[id]
		if p == nil {
			p = &entry{history: make(map[windowKey]*ring)}
			s.pending[id] = p
		}
		if !p.snap.ObservedAt.Before(r.ObservedAt) {
			continue
		}
		p.snap = model.AuthSnapshot{AuthID: id, Windows: slices.Clone(r.Windows), ObservedAt: r.ObservedAt, Source: r.Source}
		p.seenAt = nil
		p.read = nil
		for _, key := range r.Read {
			p.read = append(p.read, windowKey{kind: key.Kind, scope: key.Scope})
		}
	}
}

// exportLogins copies every recorded login instant and device digest.
func (s *Store) exportLogins() (map[string]time.Time, map[string]string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return maps.Clone(s.logins), maps.Clone(s.loginDevices)
}

// importLogins takes saved login instants, each with its device digest, for
// credentials this run has seen no login made on. An instant after now was
// stamped under a clock since set back, and is dropped.
func (s *Store) importLogins(saved map[string]time.Time, devices map[string]string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, at := range saved {
		if _, live := s.logins[id]; live || id == "" || at.IsZero() || at.After(now) {
			continue
		}
		s.logins[id] = at
		if device := devices[id]; device != "" {
			s.loginDevices[id] = device
		}
	}
}

// SaveHistory writes the store's whole history as of now, every credential's
// last reading and every login instant to path through WriteFile.
func (s *Store) SaveHistory(path string, now time.Time) error {
	logins, devices := s.exportLogins()
	body, err := json.Marshal(historyFile{Version: historyFileVersion, Auths: s.ExportHistory(now), Readings: s.exportReadings(), Logins: logins, LoginDevices: devices})
	if err != nil {
		return err
	}
	return WriteFile(path, body)
}

// WriteFile writes body to path, readable by the owner alone, by writing and
// syncing a temporary file of its own in the same directory and renaming it
// into place, so a reader never sees a partial file and two writers never
// share a temporary one. The directory is created as needed.
func WriteFile(path string, body []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = tmp.Write(body)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// LoadHistory reads a file SaveHistory wrote and imports it as loaded at now,
// its readings held for Restore. A missing file is not an error. A file of a
// newer version is left in place and reported as ErrHistoryVersion. A file
// that does not parse, or names a version no build writes, is moved aside by
// MoveAside and reported as a CorruptHistoryError;
// the store is left alone either way.
func (s *Store) LoadHistory(path string, now time.Time) error {
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var f historyFile
	parseErr := json.Unmarshal(body, &f)
	switch {
	case parseErr == nil && f.Version == historyFileVersion:
		s.ImportHistory(f.Auths, now)
		s.importReadings(f.Readings, now)
		s.importLogins(f.Logins, f.LoginDevices, now)
		return nil
	case parseErr == nil && f.Version > historyFileVersion:
		return ErrHistoryVersion
	case parseErr == nil:
		parseErr = errors.New("history file names version " + strconv.Itoa(f.Version))
	}
	aside, err := MoveAside(path, now)
	if err != nil {
		return fmt.Errorf("history file is unreadable (%v) and could not be moved aside: %w", parseErr, err)
	}
	return &CorruptHistoryError{Aside: aside, Err: parseErr}
}

// moveAsideTries bounds the names MoveAside tries for one second.
const moveAsideTries = 1000

// MoveAside renames path to path.corrupt-<unix seconds at now>, or, when
// that name is taken, to the first free one of path.corrupt-<unix>-1,
// -2 and so on, and returns the name it used. It never renames over a file
// that exists when it looks, so two files set aside in one second both
// stay.
func MoveAside(path string, now time.Time) (string, error) {
	base := path + ".corrupt-" + strconv.FormatInt(now.Unix(), 10)
	for i := range moveAsideTries {
		aside := base
		if i > 0 {
			aside += "-" + strconv.Itoa(i)
		}
		if _, err := os.Lstat(aside); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				return "", err
			}
			continue
		}
		if err := os.Rename(path, aside); err != nil {
			return "", err
		}
		return aside, nil
	}
	return "", fmt.Errorf("every name from %s to %s-%d is taken", base, base, moveAsideTries-1)
}
