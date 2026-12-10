package core

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Framed uploads end only at an explicit zero-length frame, never transport EOF.
var errIncompleteUpload = errors.New("upload ended before its end marker")

type framedUploadEncoder struct {
	source    io.Reader
	buffer    [64*1024 + 4]byte
	pending   []byte
	sourceErr error
	finished  bool
}

// NewFramedUploadEncoder frames payload reads and marks only a clean EOF.
func NewFramedUploadEncoder(source io.Reader) io.Reader { return &framedUploadEncoder{source: source} }
func (e *framedUploadEncoder) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(e.pending) == 0 {
		if e.finished {
			return 0, io.EOF
		}
		if e.sourceErr != nil {
			err := e.sourceErr
			e.sourceErr = nil
			if !errors.Is(err, io.EOF) {
				e.finished = true
				return 0, err
			}
			e.finished = true
			e.buffer[0] = 0
			e.buffer[1] = 0
			e.buffer[2] = 0
			e.buffer[3] = 0
			e.pending = e.buffer[:4]
		} else {
			n, err := e.source.Read(e.buffer[4:])
			e.sourceErr = err
			if n == 0 {
				if err == nil {
					return 0, nil
				}
				return e.Read(p)
			}
			binary.BigEndian.PutUint32(e.buffer[:4], uint32(n))
			e.pending = e.buffer[:n+4]
		}
	}
	n := copy(p, e.pending)
	e.pending = e.pending[n:]
	return n, nil
}

type framedUploadReader struct {
	source    io.Reader
	remaining uint32
	ended     bool
}

// NewFramedUploadReader decodes without reading beyond the end marker.
func NewFramedUploadReader(source io.Reader) io.Reader { return &framedUploadReader{source: source} }
func (r *framedUploadReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.ended {
		return 0, io.EOF
	}
	if r.remaining == 0 {
		var header [4]byte
		if _, err := io.ReadFull(r.source, header[:]); err != nil {
			return 0, fmt.Errorf("%w: %v", errIncompleteUpload, err)
		}
		r.remaining = binary.BigEndian.Uint32(header[:])
		if r.remaining == 0 {
			r.ended = true
			return 0, io.EOF
		}
	}
	if uint64(len(p)) > uint64(r.remaining) {
		p = p[:int(r.remaining)]
	}
	n, err := r.source.Read(p)
	r.remaining -= uint32(n)
	if errors.Is(err, io.EOF) {
		return n, fmt.Errorf("%w: %v", errIncompleteUpload, err)
	}
	return n, err
}
