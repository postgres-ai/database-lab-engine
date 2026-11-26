// Package text provides text truncation helpers.
package text

// CutText truncates text to the specified size and reports whether it was cut.
func CutText(text string, size int, separator string) (string, bool) {
	if len(text) > size {
		size -= len(separator)
		res := text[0:size] + separator

		return res, true
	}

	return text, false
}
