package output

import (
	"context"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// AnswerOptions selects how a run's progress and answer are shown.
type AnswerOptions struct {
	// Level is the output.verbosity setting.
	Level string
	// Interactive is false for nested runs and JSON, which never show live progress.
	Interactive bool
	// TTY is true when stdout is a terminal the user watches, not a parent run's pipe.
	TTY bool
	// JSON prints only the result envelope, so the answer itself is never written.
	JSON  bool
	Quiet bool
	// Structured is set for a run with --schema. Its final answer is not shown as text: the run prints the validated value with Value instead, so stdout holds nothing else, and commentary goes to stderr.
	Structured bool
	// Secrets are credential variable names whose values activity lines redact.
	Secrets []string
	// SubagentCommands is queried on status redraw ticks while commands run so the parent status line can display a child subagent's current command.
	SubagentCommands func() []SubagentCommand
}

// Answer shows one run: tool activity on stderr while the model works, then the answer on stdout. On a plain terminal text streams as it arrives; with Markdown rendering each block renders and prints as it completes; redirected output gets only the final answer, with commentary on stderr so pipes receive just the result.
type Answer struct {
	presentation *Presentation
	options      AnswerOptions
	filter       textutil.Filter
	streamed     strings.Builder
	markdown     markdownStreamer
	streamError  error
	response     string
	// held is a redirected final answer that waits for the run's outcome, because a pipe or file cannot take it back once a later check fails or the run is cancelled.
	held   string
	steps  int
	resize chan os.Signal
	done   chan struct{}
	stop   sync.Once
}

// NewAnswer starts showing a run. Activity stops when ctx ends, a terminal resize redraws the status line at the new width and a ticker keeps its elapsed time current. Close releases all three.
func (presentation *Presentation) NewAnswer(ctx context.Context, options AnswerOptions) *Answer {
	answer := &Answer{presentation: presentation, options: options, resize: make(chan os.Signal, 1), done: make(chan struct{})}
	presentation.StartActivity(options.Level, options.Interactive, options.Secrets...)
	presentation.SetSubagentLookup(options.SubagentCommands)
	signal.Notify(answer.resize, syscall.SIGWINCH)
	// A nil channel never fires, so runs without a live status line do no periodic work.
	var tick <-chan time.Time
	var ticker *time.Ticker
	if presentation.LiveActivity() {
		ticker = time.NewTicker(ActivityTick)
		tick = ticker.C
	}
	go func() {
		if ticker != nil {
			defer ticker.Stop()
		}
		for {
			select {
			case <-answer.done:
				return
			case <-ctx.Done():
				answer.presentation.CloseActivity()
				return
			case <-answer.resize:
				answer.presentation.ResizeActivity()
			case <-tick:
				answer.presentation.TickActivity()
			}
		}
	}()
	return answer
}

// streaming reports whether plain text deltas go straight to the terminal.
func (answer *Answer) streaming() bool {
	return answer.options.TTY && !answer.options.JSON && !answer.options.Quiet && !answer.options.Structured && !answer.presentation.Markdown()
}

// streamingMarkdown reports whether Markdown blocks render and print live on the terminal as they complete.
func (answer *Answer) streamingMarkdown() bool {
	return answer.options.TTY && !answer.options.JSON && !answer.options.Quiet && !answer.options.Structured && answer.presentation.Markdown()
}

// Text receives a text delta while a turn streams.
func (answer *Answer) Text(delta string) {
	if answer.streamingMarkdown() {
		if !answer.markdown.printed {
			answer.presentation.Responding()
		}
		blocks := answer.markdown.Append(delta)
		for _, block := range blocks {
			if answer.streamError == nil {
				answer.streamError = answer.markdown.Flush(answer.presentation, block)
			}
		}
		return
	}
	if !answer.streaming() {
		answer.presentation.Responding()
		return
	}
	answer.presentation.StreamingText()
	answer.presentation.BeginText()
	answer.streamed.WriteString(delta)
	if answer.streamError == nil {
		answer.streamError = Write(answer.presentation.stdout, answer.filter.Text(delta))
	}
}

// Ready marks the start of a model request.
func (answer *Answer) Ready() {
	answer.steps++
	answer.presentation.Waiting()
}

// ToolStarted shows a command of a call as it begins.
func (answer *Answer) ToolStarted(command core.Command) { answer.presentation.ToolStarted(command) }

// ToolFinished shows the result of a command of a call.
func (answer *Answer) ToolFinished(finished core.Finished, err error) {
	answer.presentation.ToolFinished(finished, err)
}

// Turn receives a completed turn's text; final is true for the turn that ends the run.
func (answer *Answer) Turn(text string, final bool) error {
	answer.presentation.ModelFinished()
	if answer.streamError != nil {
		return answer.streamError
	}
	if answer.options.Structured {
		return answer.structuredTurn(text, final)
	}
	// A step that only calls tools has no text; showing it would leave a stray blank line.
	if !final && strings.TrimSpace(text) == "" {
		answer.streamed.Reset()
		answer.markdown.Reset()
		return nil
	}
	if text != "" {
		answer.presentation.BeginText()
	}
	if answer.streaming() {
		if err := answer.finishStream(text, final); err != nil {
			return err
		}
	}
	if answer.presentation.Markdown() && !answer.options.JSON {
		return answer.renderTurn(text, final)
	}
	if final {
		answer.presentation.CloseActivity()
		answer.response = text
		if !answer.options.TTY && !answer.options.JSON {
			answer.held = text + "\n"
			return nil
		}
		if answer.options.Quiet && !answer.options.JSON {
			return Write(answer.presentation.stdout, text+"\n")
		}
		if answer.options.TTY && !answer.options.JSON {
			return Write(answer.presentation.stdout, "\n")
		}
	} else if !answer.options.TTY && !answer.options.JSON && !answer.options.Quiet {
		// Commentary on stderr is progress; a reader that cannot take it must not fail the run.
		_ = Write(answer.presentation.stderr, text+"\n")
	}
	return nil
}

// finishStream prints what the deltas did not: some streams deliver text only in the completed response, so the missing suffix is printed without repeating deltas.
func (answer *Answer) finishStream(text string, final bool) error {
	shown := answer.streamed.String()
	if strings.HasPrefix(text, shown) {
		if err := Write(answer.presentation.stdout, answer.filter.Text(text[len(shown):])); err != nil {
			return err
		}
	}
	answer.streamed.Reset()
	// Commentary must end its line before the next tool block starts on stderr.
	if !final && !strings.HasSuffix(text, "\n") {
		return Write(answer.presentation.stdout, "\n")
	}
	return nil
}

// renderTurn writes the remaining rendered Markdown of a completed turn. Blocks already streamed during Text stay on screen and are not repeated. A final turn also becomes the run's response, and a commentary turn is skipped in quiet mode.
func (answer *Answer) renderTurn(text string, final bool) error {
	defer answer.markdown.Reset()
	if final {
		answer.presentation.CloseActivity()
		answer.response = text
	}
	if final || !answer.options.Quiet {
		if answer.markdown.printed {
			flushed := answer.markdown.Flushed()
			if strings.HasPrefix(text, flushed) {
				rest := text[len(flushed):]
				if strings.TrimSpace(rest) != "" {
					if err := answer.markdown.Flush(answer.presentation, streamBlock{text: rest, isListItem: isTopLevelListItem(rest), endsList: true}); err != nil {
						return err
					}
				}
			}
		} else {
			answer.presentation.ClearActivity()
			if err := answer.presentation.Answer(text + "\n"); err != nil {
				return err
			}
		}
		if !final {
			answer.presentation.showActivity()
		}
	}
	return nil
}

// structuredTurn handles a turn of a run with a schema. A final answer is only kept, because it may still fail validation; commentary goes to stderr, so stdout holds only the value.
func (answer *Answer) structuredTurn(text string, final bool) error {
	if final {
		answer.response = text
		return nil
	}
	if strings.TrimSpace(text) == "" || answer.options.JSON || answer.options.Quiet {
		return nil
	}
	answer.presentation.ClearActivity()
	// Commentary on stderr is progress; a reader that cannot take it must not fail the run.
	_ = Write(answer.presentation.stderr, strings.TrimRight(text, "\n")+"\n")
	answer.presentation.showActivity()
	return nil
}

// Value prints the validated answer of a run with a schema: compact JSON and a newline on stdout, with nothing else, so a pipe into jq always works.
func (answer *Answer) Value(value []byte) error {
	return Write(answer.presentation.stdout, string(value)+"\n")
}

// Deliver writes a held redirected answer once the run has ended. Only a run that delivers its answer writes it: a cancelled run or one whose checks still failed keeps the answer in history and in the JSON result, and leaves stdout empty.
func (answer *Answer) Deliver(delivered bool) error {
	held := answer.held
	answer.held = ""
	if !delivered || held == "" {
		return nil
	}
	return Write(answer.presentation.stdout, held)
}

// Response is the final answer, empty until the run's last turn arrives.
func (answer *Answer) Response() string { return answer.response }

// Steps counts the model requests the run made.
func (answer *Answer) Steps() int { return answer.steps }

// Close stops activity and the resize watcher. It is safe to call more than once.
func (answer *Answer) Close() {
	answer.stop.Do(func() {
		signal.Stop(answer.resize)
		close(answer.done)
	})
	answer.presentation.CloseActivity()
}

// Compacting shows that the run summarizes its history before its next request.
func (answer *Answer) Compacting() { answer.presentation.Compacting() }
