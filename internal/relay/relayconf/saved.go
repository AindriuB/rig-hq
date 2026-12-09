package relayconf

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
)

// Clone is the saved record for one clone, keyed by clone-id in Saved.Clones.
type Clone struct {
	Path           string `json:"path"`
	ServiceID      string `json:"service_id"`
	Remote         string `json:"remote"`
	Team           string `json:"team"`
	ServiceTokenID string `json:"service_token_id"`
}

// Saved is the part of the config file the relay commands write.
type Saved struct {
	Server string
	Team   string
	Clones map[string]Clone
}

// refuseSavedInRepo applies refuseInRepo against the nearest working tree
// above path, found by its .git entry.
func refuseSavedInRepo(path string) error {
	abs, err := resolve(path)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", path, err)
	}
	for d := filepath.Dir(abs); ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return refuseInRepo(path, d)
		}
		if filepath.Dir(d) == d {
			return nil
		}
	}
}

// readMembers returns the file's top-level members; a missing file gives none.
func readMembers(path string) (map[string]json.RawMessage, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]json.RawMessage{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	return m, nil
}

func savedFrom(path string, m map[string]json.RawMessage) (Saved, error) {
	var s Saved
	for k, dst := range map[string]any{"server": &s.Server, "team": &s.Team, "clones": &s.Clones} {
		if raw, ok := m[k]; ok {
			if err := json.Unmarshal(raw, dst); err != nil {
				return Saved{}, fmt.Errorf("parse config %s: %s: %w", path, k, err)
			}
		}
	}
	return s, nil
}

// ReadSaved returns the saved members of the file; a missing file is empty.
func ReadSaved(path string) (Saved, error) {
	if err := refuseSavedInRepo(path); err != nil {
		return Saved{}, err
	}
	m, err := readMembers(path)
	if err != nil {
		return Saved{}, err
	}
	return savedFrom(path, m)
}

// UpdateSaved reads the file under an exclusive lock, applies fn, and writes it
// back (0600, temp file then rename). Members other than server, team and
// clones keep their values.
func UpdateSaved(path string, fn func(*Saved) error) error {
	if err := refuseSavedInRepo(path); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	unlock, err := lockFile(path + ".lock")
	if err != nil {
		return fmt.Errorf("lock config %s: %w", path, err)
	}
	defer unlock()
	m, err := readMembers(path)
	if err != nil {
		return err
	}
	s, err := savedFrom(path, m)
	if err != nil {
		return err
	}
	orig := s
	// fn gets its own copy of the map so an unchanged value is detectable.
	s.Clones = make(map[string]Clone, len(orig.Clones))
	for k, v := range orig.Clones {
		s.Clones[k] = v
	}
	if err := fn(&s); err != nil {
		return err
	}
	set := func(k string, v any, changed, empty bool) error {
		if !changed {
			return nil
		}
		if empty {
			delete(m, k)
			return nil
		}
		b, err := json.Marshal(v)
		m[k] = b
		return err
	}
	if err := errors.Join(
		set("server", s.Server, s.Server != orig.Server, s.Server == ""),
		set("team", s.Team, s.Team != orig.Team, s.Team == ""),
		set("clones", s.Clones, !reflect.DeepEqual(s.Clones, orig.Clones) && !(len(s.Clones) == 0 && len(orig.Clones) == 0), len(s.Clones) == 0),
	); err != nil {
		return err
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(out.Bytes())
	var cherr, serr error
	if werr == nil {
		cherr = tmp.Chmod(0o600)
		serr = tmp.Sync()
	}
	if err := errors.Join(werr, cherr, serr, tmp.Close()); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}
