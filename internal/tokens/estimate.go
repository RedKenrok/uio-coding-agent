package tokens

// class sorts runes the way byte-pair pre-tokenizers split text: words, digits, spaces, line breaks, punctuation and everything outside ASCII.
type class int

const (
	classNone class = iota
	classLower
	classUpper
	classDigit
	classSpace
	classNewline
	classPunctuation
	classOther
)

// The features of the estimate. Each is a count the text adds to one rune at a time, so the running estimate at any position is the estimate of the text before it.
const (
	lowerWord = iota
	upperWord
	longLetters
	digitGroup
	spaceRun
	extraSpace
	punctuationRun
	extraPunctuation
	newline
	nonASCII
	featureCount
)

// weights are the tokens each feature costs.
type weights [featureCount]float64

// claudeWeights are fitted by least squares on relative error against the Claude counts of every fixture variant that tools/tokencount has counted through Anthropic's token counting endpoint. On that corpus the estimate is within 18% of the count, and within 31% for a fixture left out of the fit, so a limit stated in tokens holds to about a fifth for Claude models. Claude's vocabulary is the densest measured, at about 2.1 bytes per token against 3.2 for o200k_base, so the same weights serve as the cautious estimate for an unknown tokenizer.
var claudeWeights = weights{
	lowerWord:        1.314,
	upperWord:        2.443,
	longLetters:      0.412,
	digitGroup:       1.630,
	spaceRun:         0.179,
	extraSpace:       0.068,
	punctuationRun:   0.648,
	extraPunctuation: 0.595,
	newline:          1.895,
	nonASCII:         3.364,
}

// longWord is the number of letters a word may have before each further letter adds cost; most short words are one token in every vocabulary.
const longWord = 5

// estimate adds up the weighted features of text. When profile is not nil it records the running estimate at every rune boundary.
func estimate(text string, weights weights, profile *Profile) float64 {
	var total float64
	previous, run, word := classNone, 0, 0
	if profile != nil {
		profile.offsets = make([]int, 0, len(text)+1)
		profile.counts = make([]float64, 0, len(text)+1)
	}
	for offset, character := range text {
		if profile != nil {
			profile.offsets = append(profile.offsets, offset)
			profile.counts = append(profile.counts, total)
		}
		current := classify(character)
		if current == previous {
			run++
		} else {
			run = 1
		}
		switch current {
		case classLower, classUpper:
			// A capital letter starts a new word, so CamelCase names count one word per part, as the tokenizers split them; an upper-case run followed by lower-case letters stays one word.
			startsWord := previous != classLower && previous != classUpper || current == classUpper && previous == classLower
			if startsWord {
				word = 0
				if current == classUpper {
					total += weights[upperWord]
				} else {
					total += weights[lowerWord]
				}
			}
			word++
			if word > longWord {
				total += weights[longLetters]
			}
		case classDigit:
			// Both tokenizer families split long numbers into groups of at most three digits.
			if run%3 == 1 {
				total += weights[digitGroup]
			}
		case classSpace:
			if run == 1 {
				total += weights[spaceRun]
			} else {
				total += weights[extraSpace]
			}
		case classNewline:
			total += weights[newline]
		case classPunctuation:
			if run == 1 {
				total += weights[punctuationRun]
			} else {
				total += weights[extraPunctuation]
			}
		case classOther:
			total += weights[nonASCII]
		}
		previous = current
	}
	if profile != nil {
		profile.offsets = append(profile.offsets, len(text))
		profile.counts = append(profile.counts, total)
	}
	return total
}

// classify returns the class of one rune.
func classify(character rune) class {
	switch {
	case character >= 'a' && character <= 'z':
		return classLower
	case character >= 'A' && character <= 'Z':
		return classUpper
	case character >= '0' && character <= '9':
		return classDigit
	case character == ' ' || character == '\t':
		return classSpace
	case character == '\n':
		return classNewline
	case character >= 0x80:
		return classOther
	default:
		return classPunctuation
	}
}
