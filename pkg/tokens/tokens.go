package tokens

import "strings"

// Estimate approximates token count using a word-based heuristic (~1.3 tokens/word).
// More accurate than chars/4 for English prose while remaining dependency-free.
func Estimate(text string) int64 {
	words := int64(len(strings.Fields(text)))
	if words == 0 {
		return 0
	}
	return max(1, words*13/10)
}

const inputOverheadTokens = 32

func Ceiling(inputBytes int, maxCompletion int64) (promptTokens, totalTokens int64) {
	if inputBytes > 0 {
		promptTokens = int64(inputBytes) + inputOverheadTokens
	}
	if maxCompletion < 0 {
		maxCompletion = 0
	}
	return promptTokens, promptTokens + maxCompletion
}
