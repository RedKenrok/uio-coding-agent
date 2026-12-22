// Package tokens counts or estimates how many tokens a text costs a model, so limits on what the model reads can be stated in the unit it is billed and bounded in.
//
// OpenAI models use the o200k_base encoding, which is published, so their count is exact. Claude's tokenizer is not published and other models use many different ones, so their count is an estimate from character classes with weights fitted on the Bash output corpus that tools/tokencount measures.
package tokens

import (
	"sort"
	"sync"

	"github.com/tiktoken-go/tokenizer/codec"
)

// Family names a tokenizer whose costs the package knows.
type Family string

// The families a model record can name. Generic is used for every model whose tokenizer is unknown; it uses the Claude weights, because they give the highest estimate of the families measured, so an unknown model rarely receives more than its limit.
const (
	O200k   Family = "o200k"
	Claude  Family = "claude"
	Generic Family = "generic"
)

// Families lists the values a model record accepts; empty means generic.
var Families = []string{"", string(O200k), string(Claude), string(Generic)}

// Profile is the running token count of one text, so a caller can find where a prefix or suffix reaches a budget without counting the text again for every candidate position.
type Profile struct {
	// offsets are byte positions in ascending order, starting with 0 and ending with the text length; counts holds the tokens of the text before each offset.
	offsets []int
	counts  []float64
}

// Count returns the tokens text costs a model of the family. The o200k family falls back to the estimate if the codec fails, which keeps a count available for every text.
func Count(family Family, text string) int {
	if family == O200k {
		if count, err := encoder().Count(text); err == nil {
			return count
		}
	}
	return round(estimate(text, claudeWeights, nil))
}

// Within reports whether text costs at most budget tokens.
func Within(family Family, text string, budget int) bool {
	// Every o200k token holds at least one byte, so a text never has more tokens than bytes. Short output then needs no count, and a run whose commands print little never loads the vocabulary.
	if family == O200k && len(text) <= budget {
		return true
	}
	return Count(family, text) <= budget
}

// Measure runs the family's tokenizer or estimate over text once and keeps the running count.
func Measure(family Family, text string) Profile {
	if family == O200k {
		if _, pieces, err := encoder().Encode(text); err == nil {
			profile := Profile{offsets: make([]int, 0, len(pieces)+1), counts: make([]float64, 0, len(pieces)+1)}
			profile.offsets = append(profile.offsets, 0)
			profile.counts = append(profile.counts, 0)
			offset := 0
			for index, piece := range pieces {
				offset += len(piece)
				profile.offsets = append(profile.offsets, offset)
				profile.counts = append(profile.counts, float64(index+1))
			}
			// The pieces are the token bytes of text, so they always add up to its length; the check only keeps a codec that decodes differently from cutting at the wrong byte.
			if offset == len(text) {
				return profile
			}
		}
	}
	profile := Profile{}
	estimate(text, claudeWeights, &profile)
	return profile
}

// Total returns the tokens of the whole text.
func (profile Profile) Total() int {
	if len(profile.counts) == 0 {
		return 0
	}
	return round(profile.counts[len(profile.counts)-1])
}

// Between returns the tokens of the text from byte start to byte end, measured at the nearest recorded positions at or before them.
func (profile Profile) Between(start, end int) int {
	return round(profile.at(end) - profile.at(start))
}

// Prefix returns the largest recorded byte position whose prefix costs at most budget tokens.
func (profile Profile) Prefix(budget int) int {
	index := sort.Search(len(profile.counts), func(index int) bool { return profile.counts[index] > float64(budget)+0.5 })
	if index == 0 {
		return 0
	}
	return profile.offsets[index-1]
}

// Suffix returns the smallest recorded byte position whose suffix costs at most budget tokens.
func (profile Profile) Suffix(budget int) int {
	if len(profile.counts) == 0 {
		return 0
	}
	total := profile.counts[len(profile.counts)-1]
	index := sort.Search(len(profile.counts), func(index int) bool { return total-profile.counts[index] <= float64(budget)+0.5 })
	return profile.offsets[index]
}

// at returns the running count at the last recorded position at or before offset.
func (profile Profile) at(offset int) float64 {
	index := sort.SearchInts(profile.offsets, offset+1)
	if index == 0 {
		return 0
	}
	return profile.counts[index-1]
}

// round turns an estimate into whole tokens; half a token rounds up, so an estimate never reads as cheaper than it is by rounding alone.
func round(count float64) int { return int(count + 0.5) }

var (
	encoderOnce sync.Once
	o200k       *codec.Codec
)

// encoder builds the o200k_base codec on first use. Building it loads a vocabulary of 200,000 tokens, which a run that never counts long OpenAI output should not pay for.
func encoder() *codec.Codec {
	encoderOnce.Do(func() { o200k = codec.NewO200kBase() })
	return o200k
}
