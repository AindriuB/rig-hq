package relay

import (
	"bufio"
	"encoding/gob"
	"io"
	"os"

	"github.com/AindriuB/rig-hq/internal/relay/source"
)

// Keep small scans in memory. Spill the rest while rig owns a subprocess
// slot, then release the slot before waiting for any network request.
// Gob preserves raw event bytes including whitespace and escaping.
type scanSpool struct {
	memory    []source.Item
	remaining int
	file      *os.File
	cleanup   string
	writer    *bufio.Writer
	enc       *gob.Encoder
	count     int
	err       error
}

func (s *scanSpool) add(it source.Item) error {
	if s.err != nil {
		return s.err
	}
	size := len(it.Event) + len(it.Task) + len(it.EventID) + 64
	if s.file == nil && size <= s.remaining {
		s.remaining -= size
		s.memory = append(s.memory, it)
		return nil
	}
	if s.file == nil {
		s.file, s.err = os.CreateTemp("", "rig-relay-scan-*")
		if s.err != nil {
			return s.err
		}
		// On Unix an interrupted process then leaves no event data behind.
		if os.Remove(s.file.Name()) != nil {
			s.cleanup = s.file.Name()
		}
		s.writer = bufio.NewWriter(s.file)
		s.enc = gob.NewEncoder(s.writer)
	}
	s.err = s.enc.Encode(it)
	s.count++
	return s.err
}

func (s *scanSpool) close() {
	if s.file != nil {
		_ = s.file.Close()
		if s.cleanup != "" {
			_ = os.Remove(s.cleanup)
		}
		s.file = nil
	}
}

// Read exactly the number written. Even a clean EOF before then is a
// failure, since committing the scratch cursor would skip missing events.
func (s *scanSpool) drain(send func(source.Item) outcome) (outcome, error) {
	if s.err != nil {
		return fatal, s.err
	}
	var dec *gob.Decoder
	if s.file != nil {
		if err := s.writer.Flush(); err != nil {
			return fatal, err
		}
		if _, err := s.file.Seek(0, io.SeekStart); err != nil {
			return fatal, err
		}
		dec = gob.NewDecoder(s.file)
	}
	for i, it := range s.memory {
		s.memory[i] = source.Item{}
		if o := send(it); o != committed {
			return o, nil
		}
	}
	s.memory = nil
	for range s.count {
		var it source.Item
		if err := dec.Decode(&it); err != nil {
			return fatal, err
		}
		if o := send(it); o != committed {
			return o, nil
		}
	}
	return committed, nil
}
