package state

// A clone id belongs to one path. <commonDir>/rig-relay/claim holds the id and
// the git common directory it belongs to, and Rule alone says whose an id is.

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Claim is the claim file.
type Claim struct {
	ID   string `json:"id"`
	Path string `json:"commonDir"`
}

// Standing is what Rule says of a folder.
type Standing int

const (
	Unknown Standing = iota // something cannot be read: send nothing, end no login
	Held                    // the id is another folder's: send nothing, use no login
	Owner
)

// Facts is all that Rule reads of the folder whose git directory is Common.
type Facts struct {
	Common string

	ID    string // "" with no id file
	IDErr error

	Claim    *Claim // nil with no claim file
	Damaged  bool   // the claim file is there and says nothing
	ClaimErr error

	Leads      bool // the claimed path leads to Common
	ClaimedErr error

	MachineErr error

	// The rest counts only with no claim.
	Fits   bool   // its own record names the login of ID, or config.json names it for ID
	On     bool   // one of its records is on
	Named  string // the git directory of another record that names the login of ID
	Others []Other
}

// Other is another known folder that could be read.
type Other struct {
	Common string
	ID     string
	Claim  *Claim
	Leads  bool // the path of its claim leads to the folder looked at
	Fits   bool
	On     bool
}

// Verdict is what Rule decided and what has to be written for it.
type Verdict struct {
	Standing Standing
	ID       string // the clone id it is about; "" for a folder that gets one
	Holder   string // the git directory the id belongs to, when another
	Err      error  // why it cannot be told
	Own      bool   // the folder's own id or claim cannot be read
	// Unfinished is a claim that is damaged or for another id than the id file:
	// new-id was killed.
	Unfinished bool

	Write *Claim // the claim to write
	SetID bool   // write ID to the id file
}

// Rule is the table of the clone rule. It reads nothing but its argument.
func Rule(f Facts) Verdict {
	if err := errors.Join(f.IDErr, f.ClaimErr, f.ClaimedErr, f.MachineErr); err != nil {
		return Verdict{ID: f.ID, Err: err, Own: f.IDErr != nil || f.ClaimErr != nil}
	}
	if f.Damaged {
		return Verdict{Standing: Held, ID: f.ID, Unfinished: true}
	}
	if c := f.Claim; c != nil {
		v := Verdict{Standing: Held, ID: c.ID, Holder: c.Path}
		if f.Leads {
			v.Holder = ""
		}
		switch {
		case f.ID != "" && f.ID != c.ID:
			v.Unfinished = true
		case f.Leads:
			v.Standing, v.SetID = Owner, f.ID == ""
		}
		return v
	}
	v := Verdict{Standing: Owner, ID: f.ID}
	mine := &Claim{ID: f.ID, Path: f.Common}
	if f.ID == "" {
		v.Write = mine
		return v
	}
	held := func(holder string) Verdict {
		return Verdict{Standing: Held, ID: f.ID, Holder: holder, Write: &Claim{ID: f.ID, Path: holder}}
	}
	// Another folder's claim for the id.
	var claimed *Claim
	for _, o := range f.Others {
		if o.Claim == nil || o.Claim.ID != f.ID {
			continue
		}
		if o.Leads {
			v.Write = mine
			return v
		}
		if claimed == nil {
			claimed = o.Claim
		}
	}
	if claimed != nil {
		return held(claimed.Path)
	}
	// Another folder that fits too, one that is on before one that is not.
	var fits *Other
	for i, o := range f.Others {
		if o.Claim == nil && o.ID == f.ID && o.Fits && (fits == nil || o.On && !fits.On) {
			fits = &f.Others[i]
		}
	}
	switch {
	case f.Fits:
		if fits != nil && fits.On && !f.On {
			return held(fits.Common)
		}
	case f.Named != "":
		return held(f.Named)
	case fits != nil:
		return held(fits.Common)
	case !f.On:
		// None fits: the id stays with one that is on, the first by path.
		on := ""
		for _, o := range f.Others {
			if o.Claim == nil && o.ID == f.ID && o.On && (on == "" || o.Common < on) {
				on = o.Common
			}
		}
		if on != "" {
			return held(on)
		}
	}
	v.Write = mine
	return v
}

func claimRoot(common string) string { return filepath.Join(common, "rig-relay") }

// ClaimPath is the claim file of the git directory common.
func ClaimPath(common string) string { return filepath.Join(claimRoot(common), "claim") }

// readOwn is the facts a folder's own files give. It runs no process.
func readOwn(l looker, common string) Facts {
	f := readFiles(common)
	if f.Claim != nil {
		f.Leads, f.ClaimedErr = l.leads(f.Claim.Path, common)
	}
	return f
}

// readFiles is what the id file and the claim file of common say.
func readFiles(common string) Facts {
	f := Facts{Common: common}
	id, err := NewReader(common, "").CloneID()
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		f.IDErr = err
	case id == "":
		f.IDErr = fmt.Errorf("%s is empty", filepath.Join(claimRoot(common), "clone-id"))
	default:
		f.ID = id
	}
	b, err := os.ReadFile(ClaimPath(common))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return f
	case err != nil:
		f.ClaimErr = err
		return f
	}
	var c Claim
	if json.Unmarshal(b, &c) != nil || c.ID == "" || !filepath.IsAbs(c.Path) {
		f.Damaged = true
		return f
	}
	f.Claim = &c
	return f
}

// leads says whether path is the directory common, by any path.
func (l looker) leads(path, common string) (bool, error) {
	there, err := l.stat(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	here, err := l.stat(common)
	if err != nil {
		return false, err
	}
	return os.SameFile(there, here), nil
}

// ErrNotOwner says the folder no longer owns the id a send started with.
var ErrNotOwner = errors.New("the clone id is no longer this folder's")

// Still is the question before each request: whether common still owns id. It
// reads the id and the claim again and runs no process.
func Still(common, id string) error {
	v := Rule(readOwn(newLooker(context.Background()), common))
	switch {
	case v.Standing == Unknown:
		return v.Err
	case v.Standing != Owner || v.ID != id || v.Write != nil || v.SetID:
		return ErrNotOwner
	}
	return nil
}

// WriteClaim replaces the claim of the git directory common.
func WriteClaim(common string, c Claim) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return replaceFile(claimRoot(common), "claim", b)
}

// NewCloneID is an id that no folder has.
func NewCloneID() (string, error) {
	raw := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return "", err
	}
	return "c-" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw))[:26], nil
}

// WriteCloneID replaces the id file of the git directory common.
func WriteCloneID(common, id string) error {
	return replaceFile(claimRoot(common), "clone-id", []byte(id))
}

func replaceFile(dir, name string, data []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, name+".tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	var serr error
	if werr == nil {
		serr = tmp.Sync()
	}
	if err := errors.Join(werr, serr, tmp.Close()); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return syncDir(dir)
}
