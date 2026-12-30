package multi

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// StatusVersion is the v of status.json.
const StatusVersion = 1

// The states of a pair in status.json.
const (
	Delivering       = "delivering"
	WaitingForLock   = "waiting_for_lock"
	Held             = "held"
	ApprovalRequired = "approval_required"
	SignInRequired   = "sign_in_required"
	Retrying         = "retrying"
	Off              = "off"
	Old              = "old"
)

// Status is status.json. It holds no token.
type Status struct {
	V        int       `json:"v"`
	Version  string    `json:"version"`
	Started  time.Time `json:"startedAt"`
	Pairs    []Pair    `json:"pairs"`
	Problems []Problem `json:"problems,omitempty"`
}

// Pair is one repo and one server. A held repo that no rule gives a server has
// an empty Server.
type Pair struct {
	CommonDir    string    `json:"commonDir"`
	Path         string    `json:"path,omitempty"`
	Repo         string    `json:"repo,omitempty"`
	Server       string    `json:"server,omitempty"`
	Team         string    `json:"team,omitempty"`
	State        string    `json:"state"`
	Reason       string    `json:"reason,omitempty"`
	LastDelivery time.Time `json:"lastDelivery,omitzero"`
	LastFailure  time.Time `json:"lastFailure,omitzero"`
	Commands     []string  `json:"commands,omitempty"`
}

// Problem is a file that gives no repository, or cannot be read.
type Problem struct {
	File   string `json:"file"`
	Reason string `json:"reason"`
}

// StatusPath is status.json beside machine.json.
func StatusPath(machinePath string) string {
	return filepath.Join(filepath.Dir(machinePath), "status.json")
}

// ReadStatus reads status.json; a missing file is an empty Status.
func ReadStatus(path string) (Status, error) {
	var s Status
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	err = json.Unmarshal(data, &s)
	return s, err
}

func encodeStatus(s Status) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	err := enc.Encode(s)
	return b.Bytes(), err
}

// writeStatus replaces the file as a whole, mode 0600.
func writeStatus(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	if err := errors.Join(werr, tmp.Chmod(0o600), tmp.Close()); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}
