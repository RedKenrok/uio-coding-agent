package textutil

import "strings"

// Nearest returns the candidate closest to word by edit distance, or "" when none is close enough to be a likely typo. The allowed distance grows with the word's length, so a short word is not matched to an unrelated short candidate, while a long key with a missing letter still finds its match.
func Nearest(word string, candidates []string) string {
	best, bestDistance := "", -1
	limit := max(1, min(3, len(word)/3))
	lowered := strings.ToLower(word)
	for _, candidate := range candidates {
		distance := editDistance(lowered, strings.ToLower(candidate))
		if distance <= limit && (bestDistance < 0 || distance < bestDistance) {
			best, bestDistance = candidate, distance
		}
	}
	return best
}

// editDistance counts the single-character insertions, deletions, substitutions and swaps of two neighbours that turn one word into the other. Swaps count as one edit because transposed letters are the most common typo.
func editDistance(first, second string) int {
	a, b := []rune(first), []rune(second)
	previousRow := make([]int, len(b)+1)
	row := make([]int, len(b)+1)
	beforePrevious := make([]int, len(b)+1)
	for column := range previousRow {
		previousRow[column] = column
	}
	for line := 1; line <= len(a); line++ {
		row[0] = line
		for column := 1; column <= len(b); column++ {
			cost := 1
			if a[line-1] == b[column-1] {
				cost = 0
			}
			row[column] = min(previousRow[column]+1, row[column-1]+1, previousRow[column-1]+cost)
			if line > 1 && column > 1 && a[line-1] == b[column-2] && a[line-2] == b[column-1] {
				row[column] = min(row[column], beforePrevious[column-2]+1)
			}
		}
		beforePrevious, previousRow, row = previousRow, row, beforePrevious
	}
	return previousRow[len(b)]
}
