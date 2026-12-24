// Package sse reads bounded event streams independently of transport chunk boundaries.
package sse

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Read splits a server-sent event stream into events and passes the data of each one to handle. The total size is bounded by limit, because a provider response is untrusted input; one line may take all of it, because the Responses API sends the whole output in the one line of its completed event. Only data lines are used; event names, ids and comments are ignored.
func Read(reader io.Reader, limit int64, handle func([]byte) error) error {
	if limit <= 0 {
		return errors.New("invalid SSE limit")
	}
	// One byte over the limit lets the reader tell "exactly at the limit" from "beyond it".
	limited := &io.LimitedReader{R: reader, N: limit + 1}
	buffered := bufio.NewReaderSize(limited, 64<<10)
	var data strings.Builder
	dispatch := func() error {
		if data.Len() == 0 {
			return nil
		}
		payload := strings.TrimSuffix(data.String(), "\n")
		data.Reset()
		return handle([]byte(payload))
	}
	var line []byte
	for {
		chunk, err := buffered.ReadSlice('\n')
		line = append(line, chunk...)
		// A line longer than the buffer arrives in several chunks; only the total limit bounds it.
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if len(line) > 0 {
			if lineErr := readLine(bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r")), &data, limit, dispatch); lineErr != nil {
				return lineErr
			}
			line = line[:0]
		}
		if err != nil {
			if limited.N <= 0 {
				return fmt.Errorf("provider response exceeds %s", textutil.Size(int64(limit)))
			}
			if errors.Is(err, context.Canceled) {
				return fmt.Errorf("interrupted while the answer was streaming: %w", err)
			}
			if err != io.EOF {
				return fmt.Errorf("reading the provider's answer: %w", err)
			}
			return dispatch()
		}
	}
}

// readLine handles one line: an empty line ends the event, and a data line adds to it.
func readLine(line []byte, data *strings.Builder, limit int64, dispatch func() error) error {
	if len(line) == 0 {
		return dispatch()
	}
	value, found := bytes.CutPrefix(line, []byte("data:"))
	if !found {
		return nil
	}
	value = bytes.TrimPrefix(value, []byte(" "))
	if int64(data.Len()+len(value)+1) > limit {
		return errors.New("SSE event exceeds limit")
	}
	data.Write(value)
	data.WriteByte('\n')
	return nil
}
