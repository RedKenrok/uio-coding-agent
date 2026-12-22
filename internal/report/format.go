package report

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rivo/uniseg"

	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// shortIDs gives every ID the shortest prefix, at least store.ShortIDLength characters, that no other ID shares. Commands accept any unambiguous prefix of that length as REF.
func shortIDs(ids []string) map[string]string {
	shortened := make(map[string]string, len(ids))
	for _, id := range ids {
		shortened[id] = store.ShortPrefix(id, ids...)
	}
	return shortened
}

// Ago describes a past moment the way people talk about recent work.
func Ago(unixMilliseconds int64, now time.Time) string {
	elapsed := now.Sub(time.UnixMilli(unixMilliseconds))
	switch {
	case elapsed < time.Minute:
		return "just now"
	case elapsed < time.Hour:
		return fmt.Sprintf("%d min ago", int(elapsed.Minutes()))
	case elapsed < 24*time.Hour:
		return fmt.Sprintf("%d h ago", int(elapsed.Hours()))
	case elapsed < 30*24*time.Hour:
		days := int(elapsed.Hours() / 24)
		if days == 1 {
			return "yesterday"
		}
		return fmt.Sprintf("%d days ago", days)
	}
	return time.UnixMilli(unixMilliseconds).Format("2006-01-02")
}

// CompactCount writes large counts as 1.05M or 262K, so columns stay narrow. Millions keep two decimals because context windows such as 1,050,000 differ only there.
func CompactCount(count int64) string {
	switch {
	case count >= 1_000_000:
		text := strings.TrimRight(fmt.Sprintf("%.2f", float64(count)/1_000_000), "0")
		return strings.TrimSuffix(text, ".") + "M"
	case count >= 1_000:
		return fmt.Sprintf("%dK", (count+500)/1_000)
	}
	return fmt.Sprint(count)
}

// snippet shortens text to one line of at most width terminal cells.
func snippet(text string, width int) string {
	text = strings.Join(strings.Fields(text), " ")
	if uniseg.StringWidth(text) <= width {
		return text
	}
	var builder strings.Builder
	used := 0
	state := -1
	for len(text) > 0 {
		cluster, rest, clusterWidth, next := uniseg.FirstGraphemeClusterInString(text, state)
		// One cell stays free for the ellipsis.
		if used+clusterWidth > width-1 {
			break
		}
		builder.WriteString(cluster)
		used += clusterWidth
		text, state = rest, next
	}
	return builder.String() + "…"
}

// Table aligns columns by display width, which tabwriter cannot do for wide characters.
func Table(rows [][]string) []string {
	widths := []int{}
	for _, row := range rows {
		for column, cell := range row {
			if column >= len(widths) {
				widths = append(widths, 0)
			}
			widths[column] = max(widths[column], uniseg.StringWidth(cell))
		}
	}
	lines := make([]string, len(rows))
	for rowIndex, row := range rows {
		var builder strings.Builder
		for column, cell := range row {
			builder.WriteString(cell)
			if column < len(row)-1 {
				builder.WriteString(strings.Repeat(" ", widths[column]-uniseg.StringWidth(cell)+2))
			}
		}
		lines[rowIndex] = strings.TrimRight(builder.String(), " ")
	}
	return lines
}

// ConversationLabel names a conversation for messages: "demo (01a10b2cd102)", or just the short ID when it has no name. The short ID stays unambiguous among live conversations.
func ConversationLabel(ctx context.Context, conversationStore *store.Store, conversation store.Conversation) string {
	ids := []string{conversation.ID}
	if conversations, err := conversationStore.List(ctx); err == nil {
		for _, other := range conversations {
			ids = append(ids, other.ID)
		}
	}
	short := shortIDs(ids)[conversation.ID]
	if conversation.Name == "" {
		return short
	}
	return conversation.Name + " (" + short + ")"
}

// groupDigits writes 1234567 as 1,234,567 so token totals are easy to read at a glance.
func groupDigits(number int64) string {
	digits := fmt.Sprint(number)
	for position := len(digits) - 3; position > 0 && digits[position-1] != '-'; position -= 3 {
		digits = digits[:position] + "," + digits[position:]
	}
	return digits
}

// Plural picks the singular or plural form of a noun for a count.
func Plural(count int, one, many string) string {
	if count == 1 {
		return one
	}
	return many
}
