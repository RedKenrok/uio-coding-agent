package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/mediafile"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// warnHidden warns about each attached file that the shell sandbox hides from commands. The user chose to send it, so it is sent, but the file holds secrets that then reach the provider and stay in the conversation.
func warnHidden(paths []string, hidden sandbox.Hidden, presentation *output.Presentation) {
	if hidden.Empty() {
		return
	}
	directory, err := os.Getwd()
	if err != nil {
		return
	}
	root, err := sandbox.ProjectRoot(directory)
	if err != nil {
		return
	}
	for _, path := range paths {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			continue
		}
		absolute, err := filepath.Abs(resolved)
		if err != nil {
			continue
		}
		if hiddenCredential(absolute, hidden, root) {
			_ = presentation.Line(output.Warning, "uio: "+path+" has the name of a credential file and Git does not track it, so the shell sandbox hides it from commands; its contents go to the provider and stay in this conversation.")
		} else if hiddenPath(absolute, hidden, []string{root}) {
			_ = presentation.Line(output.Warning, "uio: "+path+" matches a hidden file pattern of the shell sandbox ("+strings.Join(hidden.All(), ", ")+"); its contents go to the provider and stay in this conversation.")
		}
	}
}

// maxAttachments and maxMediaBytes bound the input of one prompt as a whole. Images and PDFs do not count against limits.input_bytes, because they are not text, so without these bounds many large screenshots could fill memory before the model check refuses them.
const (
	maxAttachments = 32
	maxMediaBytes  = 64 << 20
)

// inputTooLarge names the allowance a part did not fit: the text limit, and the room left for images and PDFs.
func inputTooLarge(name string, textLimit, mediaAllowance int) error {
	if mediaAllowance < mediafile.MaxOriginalBytes {
		return fmt.Errorf("%s does not fit: input exceeds %s of text, and images and PDFs together are limited to %d MiB", name, textutil.Size(int64(textLimit)), maxMediaBytes>>20)
	}
	return fmt.Errorf("%s does not fit: input exceeds %s of text, and an image or PDF is limited to %d MiB", name, textutil.Size(int64(textLimit)), mediafile.MaxOriginalBytes>>20)
}

// stdinHoldsInput reports whether standard input is a pipe or a file that the prompt reads, rather than a terminal or a device.
func stdinHoldsInput(options cli.Options) bool {
	info, err := os.Stdin.Stat()
	return !options.NoStdin && err == nil && info.Mode()&os.ModeCharDevice == 0
}

// isDevNull reports whether info describes /dev/null.
func isDevNull(info os.FileInfo) bool {
	null, err := os.Stat(os.DevNull)
	return err == nil && os.SameFile(info, null)
}

// errBinaryInput marks piped text that contains NUL bytes or invalid UTF-8 sequences.
var errBinaryInput = errors.New("binary input")

// utf8StreamValidator validates UTF-8 text and rejects NUL bytes incrementally across arbitrary read chunk boundaries.
type utf8StreamValidator struct {
	pending    [utf8.UTFMax]byte
	pendingLen int
}

// Write checks one chunk of bytes for NUL bytes and UTF-8 validity, carrying any valid incomplete trailing rune into the next chunk.
func (validator *utf8StreamValidator) Write(chunk []byte) error {
	if bytes.IndexByte(chunk, 0) >= 0 {
		return errBinaryInput
	}
	remaining := chunk
	if validator.pendingLen > 0 {
		for len(remaining) > 0 && validator.pendingLen < utf8.UTFMax {
			validator.pending[validator.pendingLen] = remaining[0]
			validator.pendingLen++
			remaining = remaining[1:]
			if utf8.FullRune(validator.pending[:validator.pendingLen]) {
				decoded, size := utf8.DecodeRune(validator.pending[:validator.pendingLen])
				if decoded == utf8.RuneError && size == 1 {
					return errBinaryInput
				}
				// Shift any bytes after the completed rune back to pending so nothing is skipped.
				copy(validator.pending[:], validator.pending[size:validator.pendingLen])
				validator.pendingLen -= size
				if validator.pendingLen == 0 {
					break
				}
			}
		}
		if len(remaining) == 0 {
			return nil
		}
	}
	if utf8.Valid(remaining) {
		return nil
	}
	// Check whether only the last 1..3 bytes form a valid incomplete UTF-8 prefix split across reads.
	maxSuffix := min(utf8.UTFMax-1, len(remaining))
	for suffixLen := 1; suffixLen <= maxSuffix; suffixLen++ {
		tail := remaining[len(remaining)-suffixLen:]
		if !utf8.FullRune(tail) && utf8.Valid(remaining[:len(remaining)-suffixLen]) {
			validator.pendingLen = copy(validator.pending[:], tail)
			return nil
		}
	}
	return errBinaryInput
}

// Finish rejects any incomplete trailing UTF-8 sequence left at EOF.
func (validator *utf8StreamValidator) Finish() error {
	if validator.pendingLen > 0 {
		return errBinaryInput
	}
	return nil
}

// trimRightIncompleteUTF8 removes an incomplete trailing UTF-8 sequence created by slicing a byte buffer.
func trimRightIncompleteUTF8(data []byte) []byte {
	maxSuffix := min(utf8.UTFMax-1, len(data))
	for suffixLen := 1; suffixLen <= maxSuffix; suffixLen++ {
		if !utf8.FullRune(data[len(data)-suffixLen:]) {
			return data[:len(data)-suffixLen]
		}
	}
	for len(data) > 0 && !utf8.Valid(data[max(0, len(data)-utf8.UTFMax):]) {
		data = data[:len(data)-1]
	}
	return data
}

// trimLeftIncompleteUTF8 drops leading UTF-8 continuation bytes created by slicing the start of a byte buffer.
func trimLeftIncompleteUTF8(data []byte) []byte {
	for len(data) > 0 && !utf8.RuneStart(data[0]) {
		data = data[1:]
	}
	return data
}

// appendBounded appends data to slice without growing capacity past maxCapacity, jumping to maxCapacity once past 64 KiB so large streams avoid repeated reallocations.
func appendBounded(slice, data []byte, maxCapacity int) []byte {
	needed := len(slice) + len(data)
	if needed <= cap(slice) {
		return append(slice, data...)
	}
	nextCapacity := max(cap(slice)*2, needed)
	if nextCapacity > 64<<10 {
		nextCapacity = maxCapacity
	}
	nextCapacity = min(nextCapacity, maxCapacity)
	grown := make([]byte, len(slice), nextCapacity)
	copy(grown, slice)
	return append(grown, data...)
}

// readPipedText streams UTF-8 text from prefix followed by reader within a peak memory bound near budget. When the stream fits budget, every byte is returned unchanged; when it exceeds budget, the first quarter and last three quarters are kept around an omission marker snapped to line boundaries.
func readPipedText(ctx context.Context, reader io.Reader, prefix []byte, budget int) ([]byte, int64, error) {
	if budget <= 0 {
		return nil, 0, fmt.Errorf("input exceeds %s", textutil.Size(int64(budget)))
	}
	headCapacity := budget / 4
	tailCapacity := budget - headCapacity
	head := make([]byte, 0, min(headCapacity, 4096))
	tail := make([]byte, 0, min(tailCapacity, 4096))
	tailStart := 0
	var total int64
	var validator utf8StreamValidator

	ingest := func(chunk []byte) error {
		if len(chunk) == 0 {
			return nil
		}
		if err := validator.Write(chunk); err != nil {
			return err
		}
		total += int64(len(chunk))
		if len(head) < headCapacity {
			take := min(headCapacity-len(head), len(chunk))
			head = appendBounded(head, chunk[:take], headCapacity)
			chunk = chunk[take:]
		}
		if len(chunk) == 0 || tailCapacity == 0 {
			return nil
		}
		// Keep only the last tailCapacity bytes in tail using a ring buffer so memory stays bounded.
		if len(chunk) >= tailCapacity {
			tail = appendBounded(tail[:0], chunk[len(chunk)-tailCapacity:], tailCapacity)
			tailStart = 0
			return nil
		}
		if len(tail) < tailCapacity {
			take := min(tailCapacity-len(tail), len(chunk))
			tail = appendBounded(tail, chunk[:take], tailCapacity)
			chunk = chunk[take:]
		}
		if len(chunk) > 0 {
			firstCopy := min(tailCapacity-tailStart, len(chunk))
			copy(tail[tailStart:], chunk[:firstCopy])
			tailStart = (tailStart + firstCopy) % tailCapacity
			if remainder := chunk[firstCopy:]; len(remainder) > 0 {
				copy(tail[tailStart:], remainder)
				tailStart = (tailStart + len(remainder)) % tailCapacity
			}
		}
		return nil
	}

	if err := ingest(prefix); err != nil {
		return nil, 0, err
	}
	buffer := make([]byte, 32<<10)
	for {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		bytesRead, readErr := reader.Read(buffer)
		if bytesRead > 0 {
			if err := ingest(buffer[:bytesRead]); err != nil {
				return nil, 0, err
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, 0, readErr
		}
	}
	if err := validator.Finish(); err != nil {
		return nil, 0, err
	}
	if total <= int64(budget) {
		result := make([]byte, 0, len(head)+len(tail))
		result = append(result, head...)
		result = append(result, tail...)
		return result, 0, nil
	}
	// Unroll the ring buffer in place so chronological order uses no extra allocation.
	if tailStart > 0 && len(tail) > 0 {
		slices.Reverse(tail[:tailStart])
		slices.Reverse(tail[tailStart:])
		slices.Reverse(tail)
	}
	head = trimRightIncompleteUTF8(head)
	tail = trimLeftIncompleteUTF8(tail)

	// Snap head and tail to whole lines when a newline sits in the inner half of each part.
	if newline := bytes.LastIndexByte(head, '\n'); newline >= len(head)/2 {
		head = head[:newline]
	}
	if newline := bytes.IndexByte(tail, '\n'); newline >= 0 && newline < len(tail)/2 {
		tail = tail[newline+1:]
	}

	omitted := total - int64(len(head)) - int64(len(tail))
	marker := "\n[" + textutil.Size(omitted) + " omitted]\n"
	for len(head)+len(marker)+len(tail) > budget {
		if len(marker) > budget {
			return nil, 0, fmt.Errorf("input exceeds %s", textutil.Size(int64(budget)))
		}
		excess := len(head) + len(marker) + len(tail) - budget
		if len(tail) > 0 {
			cut := min(excess, len(tail))
			tail = trimLeftIncompleteUTF8(tail[cut:])
		} else if len(head) > 0 {
			cut := min(excess, len(head))
			head = trimRightIncompleteUTF8(head[:len(head)-cut])
		} else {
			return nil, 0, fmt.Errorf("input exceeds %s", textutil.Size(int64(budget)))
		}
		omitted = total - int64(len(head)) - int64(len(tail))
		marker = "\n[" + textutil.Size(omitted) + " omitted]\n"
	}
	result := make([]byte, 0, len(head)+len(marker)+len(tail))
	result = append(result, head...)
	result = append(result, marker...)
	result = append(result, tail...)
	return result, omitted, nil
}

// readBounded reads one whole part. The first bytes say whether it is an image or PDF, so the rest is read against that kind's allowance only. One byte more than the allowance is read, so an overflow is detected without reading an unbounded stream.
func readBounded(reader io.Reader, textAllowance, mediaAllowance int) ([]byte, bool, error) {
	head := make([]byte, 12)
	count, err := io.ReadFull(reader, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, false, err
	}
	media := mediafile.Sniff(head[:count]) != ""
	allowance := textAllowance
	if media {
		allowance = mediaAllowance
	}
	rest, err := io.ReadAll(io.LimitReader(reader, int64(max(allowance-count, 0)+1)))
	return append(head[:count], rest...), media, err
}

// mediaAttachment checks that data is one whole image or PDF within the per-file limit and returns it as the attachment name. It warns when it leaves out what follows a JPEG, because the user may have joined two pictures. A PDF takes the base name of path, because both providers ask for a file name with a document and the model sees it too.
func mediaAttachment(name, path string, data []byte, presentation *output.Presentation) (store.Attachment, error) {
	item, extra, err := mediafile.InspectAttachment(data)
	switch {
	case len(data) > mediafile.MaxOriginalBytes:
		return store.Attachment{}, fmt.Errorf("%s is larger than %d MiB, the limit for an image or PDF", name, mediafile.MaxOriginalBytes>>20)
	case errors.Is(err, mediafile.ErrNotWhole):
		return store.Attachment{}, fmt.Errorf("%s starts like an image or PDF but is not one whole file: %w", name, err)
	case err != nil:
		return store.Attachment{}, fmt.Errorf("%s is %w", name, err)
	}
	if extra > 0 {
		_ = presentation.Line(output.Warning, fmt.Sprintf("uio: %s holds %s after its first picture; only the first picture is sent", name, textutil.Size(int64(extra))))
	}
	if item.IsDocument() {
		item.Name = filepath.Base(path)
		if !strings.HasSuffix(strings.ToLower(item.Name), ".pdf") {
			item.Name += ".pdf"
		}
	}
	return store.Attachment{Name: name, Media: &item}, nil
}

// inputState tracks cumulative text, media and scan budgets across a prompt's file attachments.
type inputState struct {
	textLimit     int
	used          int
	mediaUsed     int
	scanRemaining int64
	attachments   []store.Attachment
	presentation  *output.Presentation
}

// readRegular reads one regular file attachment within the remaining text or media budget.
func (state *inputState) readRegular(reader io.Reader, file fileReference, size int64) error {
	name := file.label
	if len(state.attachments) >= maxAttachments {
		return fmt.Errorf("a prompt takes at most %d attachments", maxAttachments)
	}
	// The size of a regular file is known before it is read, so a file that fits no allowance is refused without reading it.
	mediaAllowance := min(mediafile.MaxOriginalBytes, maxMediaBytes-state.mediaUsed)
	if size > int64(max(state.textLimit-state.used, mediaAllowance)) && file.first == 0 {
		return inputTooLarge(name, state.textLimit, mediaAllowance)
	}
	var data []byte
	var err error
	if file.first > 0 {
		data, err = excerpt(reader, file, state.textLimit-state.used, &state.scanRemaining)
	} else {
		var media bool
		data, media, err = readBounded(reader, state.textLimit-state.used, mediaAllowance)
		if err == nil && media && len(data) > mediaAllowance {
			return inputTooLarge(name, state.textLimit, mediaAllowance)
		}
	}
	if err != nil {
		return err
	}
	if file.first == 0 && mediafile.Sniff(data) != "" {
		state.mediaUsed += len(data)
		attachment, err := mediaAttachment(name, file.path, data, state.presentation)
		if err != nil {
			return err
		}
		state.attachments = append(state.attachments, attachment)
		return nil
	}
	state.used += len(data)
	if state.used > state.textLimit {
		return fmt.Errorf("input exceeds %s", textutil.Size(int64(state.textLimit)))
	}
	if !utf8.Valid(data) || strings.IndexByte(string(data), 0) >= 0 {
		return fmt.Errorf("%s is binary data; uio reads text, PNG, JPEG, GIF or WebP images and PDFs", name)
	}
	if len(data) > 0 || file.inline {
		clean := textutil.Clean
		if file.first > 0 {
			clean = textutil.CleanExcerpt
		}
		state.attachments = append(state.attachments, store.Attachment{Name: name, Text: clean(string(data))})
	}
	return nil
}

// readInput reads the attached files and piped stdin within the aggregate input bound. Each part is UTF-8 text, which counts against the bound, or one whole PNG, JPEG, GIF or WebP image or PDF, which has its own size limit, and each is marked as untrusted data for the model. Whether the model reads images and PDFs, and the size it reads images at, is settled once the run's model is known.
func readInput(ctx context.Context, options *cli.Options, settings config.Settings, presentation *output.Presentation) ([]store.Attachment, error) {
	limits := settings.Limits
	if !utf8.ValidString(options.Prompt) || strings.ContainsRune(options.Prompt, 0) {
		return nil, errors.New("the prompt must be UTF-8 text without NUL bytes")
	}
	if len(options.Prompt) > limits.InputBytes {
		return nil, fmt.Errorf("input exceeds %s", textutil.Size(int64(limits.InputBytes)))
	}
	if settings.Input.References && !delegatedInputs.active {
		options.References = true
	}
	state := inputState{textLimit: limits.InputBytes, used: len(options.Prompt), scanRemaining: 64 << 20, presentation: presentation}
	files, err := selectFiles(options, settings.Sandbox.Hidden())
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		path := file.label
		if !file.inline {
			warnHidden([]string{file.path}, settings.Sandbox.Hidden(), presentation)
		}
		attachment, err := file.open()
		if err != nil {
			wrapped := fmt.Errorf("cannot read attachment %s: %w", path, err)
			if errors.Is(err, os.ErrNotExist) {
				return nil, &exitcode.Caused{Cause: "input.missing", Err: wrapped}
			}
			return nil, wrapped
		}
		info, err := attachment.Stat()
		if err == nil && !info.Mode().IsRegular() {
			err = fmt.Errorf("attachment %s must be a regular file", path)
		}
		if err == nil {
			err = state.readRegular(attachment, file.fileReference, info.Size())
		}
		// The operation's result is already determined; closing this handle is cleanup only.
		_ = attachment.Close()
		if err != nil {
			return nil, err
		}
	}
	if options.NoStdin {
		return state.attachments, nil
	}
	info, err := os.Stdin.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeCharDevice != 0 {
		// A terminal has no piped input to read, and reading it would wait for the user to type. /dev/null is how a script says there is none.
		if output.TTY(os.Stdin) || isDevNull(info) {
			return state.attachments, nil
		}
		return nil, errors.New("stdin is a device, not a pipe, a file, a terminal or /dev/null; pass --no-stdin or redirect it from /dev/null")
	}
	var stdinAttachment *store.Attachment
	done := make(chan error, 1)
	go func() {
		var readErr error
		stdinAttachment, readErr = readStdinAttachment(ctx, os.Stdin, limits.InputBytes, state.used, len(state.attachments), state.mediaUsed, presentation)
		done <- readErr
	}()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case err := <-done:
			if err == nil && stdinAttachment != nil {
				state.attachments = append(state.attachments, *stdinAttachment)
			}
			return state.attachments, err
		case <-timer.C:
			if !settings.Quiet() {
				_ = presentation.Line(output.Metadata, "uio: reading stdin... (press Ctrl+C to cancel, or pass --no-stdin or </dev/null when there is none)")
			}
		}
	}
}

// readStdinAttachment reads piped or redirected stdin as either a bounded image/PDF attachment or UTF-8 text truncated with head, omission marker and tail when it exceeds the remaining text budget.
func readStdinAttachment(ctx context.Context, reader io.Reader, textLimit, textUsed, attachmentCount, mediaUsed int, presentation *output.Presentation) (*store.Attachment, error) {
	if attachmentCount >= maxAttachments {
		return nil, fmt.Errorf("a prompt takes at most %d attachments", maxAttachments)
	}
	mediaAllowance := min(mediafile.MaxOriginalBytes, maxMediaBytes-mediaUsed)
	prefix := make([]byte, 12)
	count, err := io.ReadFull(reader, prefix)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	prefix = prefix[:count]
	if len(prefix) == 0 {
		return nil, nil
	}
	if mediafile.Sniff(prefix) != "" {
		rest, readErr := io.ReadAll(io.LimitReader(reader, int64(max(mediaAllowance-len(prefix), 0)+1)))
		if readErr != nil {
			return nil, readErr
		}
		data := append(prefix, rest...)
		if len(data) > mediaAllowance {
			return nil, inputTooLarge("stdin", textLimit, mediaAllowance)
		}
		attachment, mediaErr := mediaAttachment("stdin", "stdin", data, presentation)
		if mediaErr != nil {
			return nil, mediaErr
		}
		return &attachment, nil
	}
	budget := textLimit - textUsed
	if budget <= 0 {
		return nil, fmt.Errorf("input exceeds %s", textutil.Size(int64(textLimit)))
	}
	data, omitted, textErr := readPipedText(ctx, reader, prefix, budget)
	if errors.Is(textErr, errBinaryInput) {
		return nil, errors.New("stdin is binary data; uio reads text, PNG, JPEG, GIF or WebP images and PDFs")
	}
	if textErr != nil {
		if strings.HasPrefix(textErr.Error(), "input exceeds ") {
			return nil, fmt.Errorf("input exceeds %s", textutil.Size(int64(textLimit)))
		}
		return nil, textErr
	}
	if omitted > 0 {
		_ = presentation.Line(output.Warning, fmt.Sprintf("uio: stdin truncated; %s omitted", textutil.Size(omitted)))
	}
	if len(data) == 0 {
		return nil, nil
	}
	return &store.Attachment{Name: "stdin", Text: textutil.Clean(string(data))}, nil
}
