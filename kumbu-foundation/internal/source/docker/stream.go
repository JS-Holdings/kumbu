package docker

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/js-holdings/kumbu/internal/store"
)

// maxLine bounds per-stream buffering so binary spew can't balloon memory; an
// over-long run is emitted as one line at the cap.
const maxLine = 1 << 20

// demux reads Docker's multiplexed log stream (8-byte frame header: stream
// byte, 3 zero bytes, big-endian payload length) and emits complete lines per
// stream. Frames split lines arbitrarily, so partial lines buffer across
// frames. A trailing unterminated line is flushed on EOF.
func demux(r io.Reader, emit func(store.Stream, []byte)) error {
	bufs := map[store.Stream]*lineBuf{
		store.StreamStdout: newLineBuf(store.StreamStdout, emit),
		store.StreamStderr: newLineBuf(store.StreamStderr, emit),
	}
	var hdr [8]byte
	frame := make([]byte, 32*1024)
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			for _, b := range bufs {
				b.flush()
			}
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}
			return err
		}
		stream := store.StreamStdout
		if hdr[0] == 2 {
			stream = store.StreamStderr
		}
		n := int(binary.BigEndian.Uint32(hdr[4:]))
		if cap(frame) < n {
			frame = make([]byte, n)
		}
		if _, err := io.ReadFull(r, frame[:n]); err != nil {
			bufs[stream].flush()
			return err
		}
		bufs[stream].write(frame[:n])
	}
}

// raw reads a TTY container's unmultiplexed stream; everything is stdout.
func raw(r io.Reader, emit func(store.Stream, []byte)) error {
	b := newLineBuf(store.StreamStdout, emit)
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			b.write(buf[:n])
		}
		if err != nil {
			b.flush()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

type lineBuf struct {
	stream store.Stream
	emit   func(store.Stream, []byte)
	buf    []byte
}

func newLineBuf(s store.Stream, emit func(store.Stream, []byte)) *lineBuf {
	return &lineBuf{stream: s, emit: emit}
}

func (l *lineBuf) write(p []byte) {
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			break
		}
		l.emit(l.stream, l.buf[:i])
		l.buf = l.buf[i+1:]
	}
	if len(l.buf) > maxLine {
		l.emit(l.stream, l.buf)
		l.buf = l.buf[:0]
	}
}

func (l *lineBuf) flush() {
	if len(l.buf) > 0 {
		l.emit(l.stream, l.buf)
		l.buf = l.buf[:0]
	}
}

// splitLine separates Docker's RFC3339Nano timestamp prefix from the message
// and strips a trailing \r. A line without a parsable prefix falls back to
// now — better a slightly wrong timestamp than a dropped line.
func splitLine(line []byte, now func() time.Time) (time.Time, string) {
	s := strings.TrimSuffix(string(line), "\r")
	if i := strings.IndexByte(s, ' '); i > 0 {
		if ts, err := time.Parse(time.RFC3339Nano, s[:i]); err == nil {
			return ts.UTC(), s[i+1:]
		}
	}
	return now().UTC(), s
}
