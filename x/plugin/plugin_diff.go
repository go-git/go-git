package plugin

import "github.com/go-git/go-git/v6/plumbing/diff"

var differ = newKeyWithDefault[diff.Differ]("differ", diff.NewDefault)

// Differ returns the text comparison key. The default factory uses go-diff.
// Register a replacement before the first patch or blame operation.
// Each operation resolves a separate instance and reuses it for its comparisons.
func Differ() key[diff.Differ] {
	return differ
}
