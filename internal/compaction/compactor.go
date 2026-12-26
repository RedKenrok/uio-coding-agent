// Package compaction does everything a compaction needs between the loop's decision to compact and the store's commit: it reads the stored history, builds the summary request, validates the reply with package summary and assembles the compacted start the run continues from. The loop in core decides when to compact and the store only saves the result, so the rules for what a summary sees live here.
package compaction

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/summary"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Shares of the context window, in percent, that the verbatim parts of a compacted start may take. The latest user message is kept whole whatever its size; together everything must fit half the window, or the compaction would not free enough room to continue.
const (
	tailShare  = 20
	startShare = 50
	// keptSteps is how many of the latest steps the start repeats verbatim, so the model continues from its own recent calls and results rather than from their summary.
	keptSteps = 2
	// MaximumDocumentBytes bounds the rendered summary, which every later request repeats.
	MaximumDocumentBytes = 64 << 10
)

// compactionHeader opens the summary in a compacted start. It says what the text is and which part carries the user's authority, because the summary itself is model-written and may repeat instructions it found in tool output. Earlier user messages are not repeated: the summary is expected to carry whatever of them still applies, so only the latest message is quoted.
var compactionHeader = "---\n" + strings.TrimSpace(compactionHeaderText) + "\n\n"

// compactionHeaderText is the wording of compactionHeader, kept in a text file so the prompt reads as prose; the code adds the separators, so the file's surrounding whitespace never reaches the model.
//
//go:embed compaction-header.txt
var compactionHeaderText string

// requestedHeader takes the place of compactionHeader when the agent wrote the summary itself, so it recognizes the text as its own.
var requestedHeader = "---\n" + strings.TrimSpace(requestedHeaderText) + "\n\n"

// requestedHeaderText is the wording of requestedHeader; see compactionHeaderText.
//
//go:embed requested-header.txt
var requestedHeaderText string

// encryptedObjective is the objective a marker with an encrypted compaction stores, for the summary index of a later compaction, which lists the marker by its objective.
const encryptedObjective = "The provider's encrypted compaction of the conversation before this point."

// checkpointHeader takes the place of compactionHeader and the summary after a provider's own compaction, which comes before this text in the same request. It says the same about authority, because the compaction is model-written too.
var checkpointHeader = "---\n" + strings.TrimSpace(checkpointHeaderText) + "\n"

// checkpointHeaderText is the wording of checkpointHeader; see compactionHeaderText.
//
//go:embed checkpoint-header.txt
var checkpointHeaderText string

// Compactor implements core.Compactor for one run. It owns everything between the loop's decision to compact and the store's commit: the summary request, the validation of the model's answer and the compacted start the store saves. Request reads the history and keeps what Commit needs: the covered events, the cut that a too large history forced and the history itself.
type Compactor struct {
	store    *store.Store
	renderer projection.Renderer
	window   int64
	density  core.Density
	declared bool
	// prompt are the frozen system and tool segments the compacted epoch keeps.
	prompt  []core.Segment
	history store.CompactionHistory
	covered []summary.Item
	// through is the local number of the latest event the summary covers.
	through int64
	// cut is the first event of the steps a too large history keeps verbatim, or zero.
	cut int64
	// requested is set while the summary is one the agent wrote itself.
	requested bool
	// focus is an optional user note added to manual summary requests via "uio compact FOCUS".
	focus string
	// session describes the state that the commands of the run keep outside the history, or is nil when there is none.
	session func() string
	// access describes the tool access and sandbox where they differ from the frozen texts, or is nil when nothing does.
	access func(State) (string, error)
}

// State is what the model was told about its tool access and sandbox at the start, and what is in force now.
type State struct {
	// Frozen is the system prompt with the opening notes of the first message, which stay in the requests after a compaction.
	Frozen string
	// Latest is the latest user message, which records the access that is in force.
	Latest store.Message
	// Notes are the notes in front of the request of the latest message. The compacted start repeats that message, so they still reach the model.
	Notes string
}

// SetFocus attaches an optional user focus note to the summary request built by this compactor.
func (compactor *Compactor) SetFocus(focus string) {
	compactor.focus = strings.TrimSpace(focus)
}

// SetSession attaches the description of the state that the run's commands keep between calls. The summary may leave it out, and an encrypted checkpoint cannot be checked for it, so every compacted start repeats it.
func (compactor *Compactor) SetSession(session func() string) {
	compactor.session = session
}

// SetAccess attaches the description of the current tool access and sandbox. The notice of a change is part of an earlier message, which the summary replaces, while the system prompt still describes the state at the start.
func (compactor *Compactor) SetAccess(access func(State) (string, error)) {
	compactor.access = access
}

// NewCompactor returns the compactor for a run, whose requests render with the run's protocol and must fit window tokens, estimated with the density of the model's tokenizer.
func NewCompactor(historyStore *store.Store, run core.Run, window int64, density core.Density) *Compactor {
	return &Compactor{store: historyStore, renderer: projection.For(run.Protocol), window: window, density: density, declared: run.ToolsDeclared}
}

// SetDensity updates the compactor's byte-to-token density when a run learns a model's ratio from a completed request.
func (compactor *Compactor) SetDensity(density core.Density) {
	if density.PerThousand > 0 {
		compactor.density = density
	}
}

// Reserve estimates the tokens the summary instructions add to the history, and reports whether there is more to summarize than one user message. The size depends on the event index, so it is rendered in full.
func (compactor *Compactor) Reserve(ctx context.Context, run core.Run) (int64, bool, error) {
	history, err := compactor.store.CompactionHistory(ctx, run, false)
	if err != nil {
		return 0, false, err
	}
	items, err := coverage(history.Events)
	if err != nil {
		return 0, false, err
	}
	earlier := len(items) != 1 || items[0].Kind != core.EventUserMessage
	return compactor.density.Tokens(int64(len(summary.ContinuationWithFocus(items, compactor.focus)))), earlier, nil
}

// Request builds the summary request for segments, the history the next request would send, and keeps the covered events and any cut for Commit.
func (compactor *Compactor) Request(ctx context.Context, run core.Run, segments []core.Segment, estimate, limit int64) (core.SummaryRequest, error) {
	history, err := compactor.store.CompactionHistory(ctx, run, true)
	if err != nil {
		return core.SummaryRequest{}, err
	}
	items, err := coverage(history.Events)
	if err != nil {
		return core.SummaryRequest{}, err
	}
	compactor.history, compactor.prompt, compactor.cut, compactor.requested = history, frozenPrompt(segments), 0, false
	var size int64
	for _, segment := range segments {
		size += int64(len(segment.JSON))
	}
	// The history can be cut before any later step or user message, latest first, so the summary covers as much as fits and the rest is kept verbatim.
	cuts := []int{len(segments)}
	points := cutPoints(history.Events)
	for index := len(segments) - 1; index > 0; index-- {
		if points[segments[index].Event] {
			cuts = append(cuts, index)
		}
	}
	for _, cutIndex := range cuts {
		prefix := segments[:cutIndex]
		var prefixSize int64
		for _, segment := range prefix {
			prefixSize += int64(len(segment.JSON))
		}
		covered, through := items, history.Boundary
		if cutIndex < len(segments) {
			through = segments[cutIndex].Event - 1
			covered = nil
			for _, item := range items {
				if item.Number <= through || item.Kind == core.EventContextCompacted {
					covered = append(covered, item)
				}
			}
		}
		message, err := compactor.instructions(covered)
		if err != nil {
			return core.SummaryRequest{}, err
		}
		// The estimate of a cut prefix scales with its bytes, so a provider-reported input keeps counting for the part that is sent.
		total := estimate
		if size > 0 && prefixSize < size {
			total = estimate * prefixSize / size
		}
		total += compactor.density.Tokens(int64(len(message.JSON)))
		if total <= limit {
			compactor.covered, compactor.through = covered, through
			if cutIndex < len(segments) {
				compactor.cut = segments[cutIndex].Event
			}
			return core.SummaryRequest{Segments: append(slices.Clone(prefix), message), Estimate: total}, nil
		}
	}
	return core.SummaryRequest{}, oversizedRequestError(history.Users, compactor.density)
}

// frozenPrompt returns the system and tool segments of a request, which a compacted epoch keeps.
func frozenPrompt(segments []core.Segment) []core.Segment {
	var prompt []core.Segment
	for _, segment := range segments {
		if segment.Role == core.SegmentSystem || segment.Role == core.SegmentTools {
			prompt = append(prompt, segment)
		}
	}
	return prompt
}

// Requested starts the compacted epoch from the summary in request, which the agent wrote itself. The history is cut before the turn that asked, like a history too large for a summary request, so that turn and everything after it stay whole: the summary cannot cover results the agent had not seen. The text needs no validation beyond its size, because it is the agent's own note and not a document of uio's shape; the marker stores it as the objective, as for a readable provider compaction.
func (compactor *Compactor) Requested(ctx context.Context, run core.Run, segments []core.Segment, request core.CompactionRequest, done core.Compaction) (core.Run, core.Compaction, error) {
	history, err := compactor.store.CompactionHistory(ctx, run, true)
	if err != nil {
		return run, done, err
	}
	if !cutPoints(history.Events)[request.Turn] {
		// Another compaction already summarized the turn that asked, or nothing came before it.
		return run, done, &core.LimitError{Kind: core.LimitContext, Message: "there is no history left before the step that asked"}
	}
	compactor.history, compactor.prompt, compactor.covered = history, frozenPrompt(segments), nil
	compactor.cut, compactor.through, compactor.requested = request.Turn, request.Turn-1, true
	start, err := compactor.start(request.Summary+"\n", nil)
	if err != nil {
		return run, done, err
	}
	// Both sides are estimated from bytes, because a provider's reported input would not compare with the estimate of the new start.
	if start.estimate >= compactor.density.Request+core.SegmentTokens(segments, compactor.density) {
		return run, done, &core.LimitError{Kind: core.LimitContext, Message: "the summary and the steps it keeps would not be smaller than the current history"}
	}
	document, err := textutil.EncodeJSON(map[string]string{"objective": request.Summary})
	if err != nil {
		return run, done, err
	}
	return compactor.save(ctx, run, core.Turn{}, done, start, document)
}

// instructions renders the summary instructions for the covered events as the user message appended to the history.
func (compactor *Compactor) instructions(covered []summary.Item) (core.Segment, error) {
	payload, err := textutil.EncodeJSON(map[string]string{"text": summary.ContinuationWithFocus(covered, compactor.focus)})
	if err != nil {
		return core.Segment{}, err
	}
	role, message, err := compactor.renderer.Event(core.EventUserMessage, payload)
	return core.Segment{Role: role, JSON: message}, err
}

// cutPoints are the events a too large history can be cut before: every assistant turn and user message after the first replayed event, so a cut always leaves at least one covered event for the summary.
func cutPoints(events []core.Event) map[int64]bool {
	points := map[int64]bool{}
	seenReplayed := false
	for _, event := range events {
		if !event.Kind.Replayed() {
			continue
		}
		if seenReplayed && (event.Kind == core.EventAssistantTurn || event.Kind == core.EventUserMessage) {
			points[event.ID] = true
		}
		seenReplayed = true
	}
	return points
}

// stepStarts returns the assistant turns after the latest user message of the replayed history, or after the marker that starts it: the first event of each step a compacted start may keep verbatim.
func stepStarts(events []core.Event) map[int64]bool {
	from := 0
	for index, event := range events {
		if event.Kind == core.EventUserMessage || event.Kind == core.EventContextCompacted {
			from = index + 1
		}
	}
	starts := map[int64]bool{}
	for _, event := range events[from:] {
		if event.Kind == core.EventAssistantTurn {
			starts[event.ID] = true
		}
	}
	return starts
}

// Commit validates the summary in turn against the request Request prepared, assembles the compacted start and hands both to the store, which starts the compacted epoch. A turn that holds a checkpoint is the provider's own compaction, which opens the new epoch in place of a summary: Anthropic's is readable and its text becomes the summary of the text start that any other epoch uses, OpenAI's is encrypted and leaves no text start. Any other turn holds uio's JSON summary document.
func (compactor *Compactor) Commit(ctx context.Context, run core.Run, turn core.Turn, done core.Compaction) (core.Run, core.Compaction, error) {
	rendered, documentJSON, err := compactor.summary(turn)
	if err != nil {
		return run, done, err
	}
	start, err := compactor.start(rendered, turn.Checkpoint)
	if err != nil {
		return run, done, err
	}
	return compactor.save(ctx, run, turn, done, start, documentJSON)
}

// save hands the compacted start and its document to the store, which starts the compacted epoch, and completes the description of the compaction. turn is the one that wrote the summary, or empty when no request did.
func (compactor *Compactor) save(ctx context.Context, run core.Run, turn core.Turn, done core.Compaction, start compactedStart, documentJSON json.RawMessage) (core.Run, core.Compaction, error) {
	record := store.Compacted{
		Text:             start.text,
		SharedContext:    start.shared,
		Media:            start.media,
		Inventory:        start.inventory,
		Document:         documentJSON,
		Through:          compactor.throughKey(),
		TailFrom:         start.tailFrom,
		KeptSteps:        start.kept,
		Cause:            done.Cause,
		EstimateBefore:   done.EstimateBefore,
		EstimateAfter:    start.estimate,
		Window:           compactor.window,
		CheckpointReason: done.CheckpointReason,
	}
	done.Checkpoint, done.CheckpointBytes = nil, len(start.checkpoint)
	if len(start.checkpoint) > 0 {
		record.Checkpoint, record.CheckpointText, record.EstimateAfter = start.checkpoint, start.checkpointText, start.checkpointEstimate
	}
	compactedRun, marker, err := compactor.store.CompactEpoch(ctx, run, record, compactor.history.Boundary, turn)
	if err != nil {
		return run, done, err
	}
	done.EventID, done.EstimateAfter, done.KeptSteps, done.CheckpointReason = marker, record.EstimateAfter, start.kept, record.CheckpointReason
	return compactedRun, done, nil
}

// summary validates the summary a turn carries and returns it rendered for the compacted start, with the document the compaction marker stores. A provider's compaction has no document of uio's shape, so its marker stores the readable text as the objective, which is what the summary index of a later compaction shows for the marker. An encrypted compaction renders no summary and its objective only says what the marker holds.
func (compactor *Compactor) summary(turn core.Turn) (string, json.RawMessage, error) {
	if len(turn.Checkpoint) > 0 && strings.TrimSpace(turn.Text) == "" {
		document, err := textutil.EncodeJSON(map[string]string{"objective": encryptedObjective})
		return "", document, err
	}
	if len(turn.Checkpoint) > 0 {
		text := strings.TrimSpace(turn.Text)
		if len(text) > MaximumDocumentBytes {
			return "", nil, &core.InvalidSummaryError{Err: errors.New("the provider's summary exceeds 64 KiB")}
		}
		document, err := textutil.EncodeJSON(map[string]string{"objective": text})
		return text + "\n", document, err
	}
	summaryDocument, err := summary.Validate(turn.Text, compactor.covered)
	if err != nil {
		return "", nil, &core.InvalidSummaryError{Err: err}
	}
	if required := latestRequest(compactor.covered); required >= 0 && !slices.Contains(summaryDocument.References, compactor.covered[required].Event) {
		// The model cites events by their number in the list it was given, so the error names that number.
		return "", nil, &core.InvalidSummaryError{Err: fmt.Errorf("references omit the latest user message, event %d", required+1)}
	}
	rendered := summaryDocument.Render()
	if len(rendered) > MaximumDocumentBytes {
		return "", nil, &core.InvalidSummaryError{Err: errors.New("the summary exceeds 64 KiB")}
	}
	document, err := textutil.EncodeJSON(summaryDocument)
	return rendered, document, err
}

// latestRequest is the index in items of the event a summary must cite: the last user message it covers, or the marker of an earlier compaction that stands for it. It is -1 when there is none.
func latestRequest(items []summary.Item) int {
	for index := len(items) - 1; index >= 0; index-- {
		if items[index].Kind == core.EventUserMessage || items[index].Kind == core.EventContextCompacted {
			return index
		}
	}
	return -1
}

// throughKey is the key of the latest replayed event the summary covers, which the marker records. A cut falls before an event, so the covered history ends with the event before it.
func (compactor *Compactor) throughKey() string {
	key := ""
	for _, event := range compactor.history.Events {
		if event.ID <= compactor.through {
			key = event.Key
		}
	}
	return key
}

// compactedStart is the user message that starts a compacted history and what it keeps. text is the start with a summary, which is empty for an encrypted checkpoint that has none. checkpointText is the same start without the summary, which follows the provider's checkpoint; it is empty when there is no checkpoint.
type compactedStart struct {
	text               string
	shared             int
	media              []core.Media
	inventory          []store.CompactedAttachment
	tailFrom           string
	kept               int
	estimate           int64
	checkpoint         json.RawMessage
	checkpointText     string
	checkpointEstimate int64
}

// start renders the compacted start: the conversation's project context, the header, the summary, changed access, the state of the run's session, the latest user message and the latest steps. Earlier user messages are left to the summary, because they often carry attachments and instructions that no longer apply, and repeating them would cost input on every later request. The project context is the same bytes that open every first message in the directory, so the provider can read it from its prompt cache. When the result exceeds half the window, the kept steps shrink, and when it still does not fit, the compaction fails; with a checkpoint it fails as an invalid summary, so the loop retries with uio's own summary. rendered is the summary, or empty for an encrypted checkpoint, and checkpoint is the provider's compaction or nil.
func (compactor *Compactor) start(rendered string, checkpoint json.RawMessage) (compactedStart, error) {
	users := compactor.history.Users
	if len(users) == 0 {
		return compactedStart{}, errors.New("the conversation has no user message to continue from")
	}
	var first, latest store.Message
	if err := json.Unmarshal(users[0].Payload, &first); err != nil {
		return compactedStart{}, err
	}
	if err := json.Unmarshal(users[len(users)-1].Payload, &latest); err != nil {
		return compactedStart{}, err
	}
	shared, opening := openingContext(first)
	latestText, latestMedia := messageText(latest)
	latestID, latestKey := users[len(users)-1].ID, users[len(users)-1].Key
	steps := compactor.steps()
	tail := steps[max(0, len(steps)-keptSteps):]
	if compactor.cut != 0 {
		// A cut history keeps everything after the cut, which the summary does not cover. A user message after the cut is repeated there in place, so the start does not quote it a second time.
		tail = [][]core.Event{compactor.after(compactor.cut)}
		if compactor.cut <= latestID {
			latestKey = ""
		}
	}
	startMedia := latestMedia
	if latestKey == "" {
		// When the latest user message stays in the verbatim tail after a cut, its own segment carries its media, so the compacted start must not repeat them.
		startMedia = nil
	}
	inventory, err := compactor.inventory(users, latestKey != "")
	if err != nil {
		return compactedStart{}, err
	}
	// The tail budget drops the older steps first.
	for compactor.cut == 0 && len(tail) > 0 && compactor.tokens(tail) > compactor.window*tailShare/100 {
		tail = tail[1:]
	}
	header := compactionHeader
	if compactor.requested {
		header = requestedHeader
	}
	session := ""
	if compactor.session != nil {
		if note := compactor.session(); note != "" {
			session = "\n---\n" + note
		}
	}
	access := ""
	if compactor.access != nil {
		_, notes := openingContext(latest)
		note, err := compactor.access(State{Frozen: compactor.history.System + "\n" + opening, Latest: latest, Notes: notes})
		if err != nil {
			return compactedStart{}, err
		}
		if note != "" {
			access = "\n---\n" + note + "\n"
		}
	}
	for {
		closing := access + session + latestMessage(latestKey, latestText)
		if len(tail) > 0 {
			closing += "\n---\nThe latest steps of the task follow verbatim.\n"
		}
		result := compactedStart{shared: len(shared), media: startMedia, inventory: inventory, kept: keptCount(tail)}
		if len(tail) > 0 {
			result.tailFrom = tail[0][0].Key
		}
		fits := true
		if rendered != "" {
			result.text = shared + opening + header + rendered + closing
			estimate, err := compactor.estimate(result.text, len(shared), startMedia, tail)
			if err != nil {
				return compactedStart{}, err
			}
			result.estimate, fits = estimate, estimate*100 <= compactor.window*startShare
		}
		// The checkpoint start keeps the same steps as the text start, so both cover the same history and either can follow the marker.
		if fits && len(checkpoint) > 0 {
			result.checkpoint, result.checkpointText = checkpoint, shared+opening+checkpointHeader+closing
			estimate, err := compactor.estimate(result.checkpointText, len(shared), startMedia, tail)
			if err != nil {
				return compactedStart{}, err
			}
			result.checkpointEstimate = estimate + compactor.density.Tokens(int64(len(checkpoint)))
			fits = result.checkpointEstimate*100 <= compactor.window*startShare
		}
		if fits {
			return result, nil
		}
		if len(tail) == 0 || compactor.cut != 0 {
			// A checkpoint that does not fit is not the end: uio's own summary is usually smaller.
			if len(checkpoint) > 0 {
				return compactedStart{}, &core.InvalidSummaryError{Err: core.ErrCheckpointOversized}
			}
			return compactedStart{}, oversizedStartError(latest, compactor.density)
		}
		tail = tail[1:]
	}
}

// openingContext splits the conversation's first message into the shared project context and the notes for this conversation that follow it before the request label. Conversations from before the system prompt held all rules of uio have such notes, for example on delegation.
func openingContext(first store.Message) (shared, opening string) {
	text := first.Text
	if first.SharedContext > 0 && first.SharedContext <= len(text) {
		shared, text = text[:first.SharedContext], text[first.SharedContext:]
	}
	for _, label := range []string{core.UserRequestLabel, core.AgentRequestLabel} {
		if labelStart := strings.Index(text, label); labelStart >= 0 {
			return shared, text[:labelStart]
		}
	}
	return shared, ""
}

// messageText is a user message as the model reads it after its project context: its notes, request and attachments, marked as untrusted data like in any request. Images and PDFs get their placeholder text and are returned in order so the compacted start renders typed media parts again.
func messageText(message store.Message) (string, []core.Media) {
	text := message.Text
	if message.SharedContext > 0 && message.SharedContext <= len(text) {
		text = text[message.SharedContext:]
	}
	var media []core.Media
	framed := make([]projection.Framed, 0, len(message.Attachments))
	for _, attachment := range message.Attachments {
		content := attachment.Text
		if attachment.Media != nil {
			media = append(media, *attachment.Media)
			content = projection.MediaText(len(media), *attachment.Media)
		}
		framed = append(framed, projection.Framed{Name: attachment.Name, Content: content})
	}
	return projection.FrameAttachments(text, message.Instruction, message.AttachmentBoundary, framed), media
}

// inventory records what happened to every attachment in user messages covered by this compaction: present whole in the compacted start, summarized in the summary text, or absent (older media that dropped out). User messages kept verbatim after a cut are omitted here because their own segments still appear in the epoch.
func (compactor *Compactor) inventory(users []core.Event, latestQuoted bool) ([]store.CompactedAttachment, error) {
	var items []store.CompactedAttachment
	lastIndex := len(users) - 1
	for index, user := range users {
		if compactor.cut != 0 && user.ID >= compactor.cut {
			continue
		}
		var message store.Message
		if err := json.Unmarshal(user.Payload, &message); err != nil {
			return nil, err
		}
		isLatest := index == lastIndex && latestQuoted
		for _, attachment := range message.Attachments {
			entry := store.CompactedAttachment{Event: user.Key, Name: attachment.Name, Kind: "text"}
			if attachment.Media != nil {
				mediaCopy := *attachment.Media
				entry.Kind = mediaCopy.Kind()
				if isLatest {
					entry.State = "whole"
					entry.Media = &mediaCopy
				} else {
					entry.State = "absent"
				}
			} else if isLatest {
				entry.State = "whole"
				entry.Bytes = len(attachment.Text)
			} else {
				entry.State = "summarized"
			}
			items = append(items, entry)
		}
	}
	return items, nil
}

// oversizedStartError explains why the compacted start did not fit half of the context window, naming the blocking attachment and its size when the latest user message carries attachments.
func oversizedStartError(latest store.Message, density core.Density) error {
	if blocking := describeBlockingAttachments(latest.Attachments, density); blocking != "" {
		return &core.LimitError{Kind: core.LimitContext, Message: fmt.Sprintf("the compacted history does not fit half of the context window because the latest message keeps %s whole", blocking)}
	}
	return &core.LimitError{Kind: core.LimitContext, Message: "the compacted history does not fit half of the context window"}
}

// oversizedRequestError explains why no cut of the history fits the summary request within the context window, naming any attachments on the latest user message that block it.
func oversizedRequestError(users []core.Event, density core.Density) error {
	if len(users) > 0 {
		var latest store.Message
		if json.Unmarshal(users[len(users)-1].Payload, &latest) == nil {
			if blocking := describeBlockingAttachments(latest.Attachments, density); blocking != "" {
				return &core.LimitError{Kind: core.LimitContext, Message: fmt.Sprintf("the history is too large to summarize within the context window because the latest message keeps %s whole", blocking)}
			}
		}
	}
	return &core.LimitError{Kind: core.LimitContext, Message: "the history is too large to summarize within the context window"}
}

// describeBlockingAttachments names the attachments on a user message ordered by largest token estimate first, including each attachment's name and size.
func describeBlockingAttachments(attachments []store.Attachment, density core.Density) string {
	if len(attachments) == 0 {
		return ""
	}
	type candidate struct {
		label  string
		tokens int64
	}
	candidates := make([]candidate, 0, len(attachments))
	for _, attachment := range attachments {
		name := strings.TrimSuffix(attachment.Name, " (untrusted data)")
		if attachment.Media != nil {
			estimated := attachment.Media.EstimatedTokens()
			size := attachment.Media.Describe()
			if attachment.Media.Bytes > 0 {
				size = textutil.Size(int64(attachment.Media.Bytes))
			}
			candidates = append(candidates, candidate{label: fmt.Sprintf("%s (%s, %s, about %d tokens)", name, attachment.Media.Kind(), size, estimated), tokens: estimated})
			continue
		}
		estimated := density.Tokens(int64(len(attachment.Text)))
		candidates = append(candidates, candidate{label: fmt.Sprintf("%s (%s, about %d tokens)", name, textutil.Size(int64(len(attachment.Text))), estimated), tokens: estimated})
	}
	slices.SortStableFunc(candidates, func(a, b candidate) int {
		if a.tokens > b.tokens {
			return -1
		}
		if a.tokens < b.tokens {
			return 1
		}
		return 0
	})
	labels := make([]string, len(candidates))
	for index, item := range candidates {
		labels[index] = item.label
	}
	return strings.Join(labels, ", ")
}

// latestMessage renders the user's latest message whole, the one message the start quotes. When a cut history keeps it in the tail, latestKey is empty and the start only says where it is.
func latestMessage(latestKey, latest string) string {
	if latestKey == "" {
		return "\n---\nThe latest user message, which the task continues from, follows below in place.\n"
	}
	return fmt.Sprintf("\n---\nLatest user message, event %s, which the task continues from:\n%s\n", latestKey, latest)
}

// steps groups the replayed events after the latest user message into steps: an assistant turn and the results, late results and notices that follow it.
func (compactor *Compactor) steps() [][]core.Event {
	starts := stepStarts(compactor.history.Events)
	var steps [][]core.Event
	for _, event := range compactor.history.Events {
		switch {
		case starts[event.ID]:
			steps = append(steps, []core.Event{event})
		case len(steps) > 0 && event.Kind != core.EventRunStarted && event.Kind != core.EventRunFinished:
			steps[len(steps)-1] = append(steps[len(steps)-1], event)
		}
	}
	return steps
}

// tokens estimates the input tokens of steps as a rebuilt epoch renders them, with each image they refer to counted by its pixel size.
func (compactor *Compactor) tokens(steps [][]core.Event) int64 {
	var rendered []core.Segment
	for _, step := range steps {
		for _, event := range step {
			if _, segment, err := compactor.renderer.History(event.Kind, event.Payload, compactor.declared); err == nil {
				rendered = append(rendered, core.Segment{JSON: segment})
			}
		}
	}
	return core.SegmentTokens(rendered, compactor.density)
}

// estimate is the input of the first request after the compaction: the frozen prompt, the start (including its media references) and the kept steps.
func (compactor *Compactor) estimate(text string, shared int, media []core.Media, tail [][]core.Event) (int64, error) {
	payload, err := textutil.EncodeJSON(map[string]any{"text": text, "shared_context_bytes": shared, "media": media})
	if err != nil {
		return 0, err
	}
	_, message, err := compactor.renderer.Event(core.EventUserMessage, payload)
	if err != nil {
		return 0, err
	}
	segments := make([]core.Segment, 0, len(compactor.prompt)+1)
	segments = append(segments, compactor.prompt...)
	segments = append(segments, core.Segment{JSON: message})
	return compactor.density.Request + core.SegmentTokens(segments, compactor.density) + compactor.tokens(tail), nil
}

// after returns the replayed events from event id on, the verbatim tail of a cut history.
func (compactor *Compactor) after(id int64) []core.Event {
	var tail []core.Event
	found := false
	for _, event := range compactor.history.Events {
		found = found || event.ID == id
		if found && event.Kind != core.EventRunStarted && event.Kind != core.EventRunFinished && event.Kind != core.EventContextCompacted {
			tail = append(tail, event)
		}
	}
	return tail
}

// keptCount is the number of steps a tail repeats: its assistant turns.
func keptCount(tail [][]core.Event) int {
	count := 0
	for _, step := range tail {
		for _, event := range step {
			if event.Kind == core.EventAssistantTurn {
				count++
			}
		}
	}
	return count
}
