/*
2026 © Postgres.ai
*/

package zfscmd

import (
	"regexp"
	"strings"
)

// parentReference is a path component zfs never accepts; rejecting it keeps a name from walking up a path
// when it is later used to build one.
const parentReference = ".."

// The accepted names are a subset of what zfs allows: no whitespace, no characters with a meaning in
// a shell, a URL or a property list, and no leading hyphen.
var (
	datasetNameRe  = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.:/-]*$`)
	snapshotNameRe = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.:/-]*@[a-zA-Z0-9_][a-zA-Z0-9_.:-]*$`)
	bookmarkNameRe = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.:/-]*#[a-zA-Z0-9_][a-zA-Z0-9_.:-]*$`)
)

// IsDatasetName reports whether name is a safe filesystem name, such as pool/dataset.
func IsDatasetName(name string) bool {
	return datasetNameRe.MatchString(name) && !strings.Contains(name, parentReference)
}

// IsSnapshotName reports whether name is a safe snapshot name, such as pool/dataset@snapshot.
func IsSnapshotName(name string) bool {
	return snapshotNameRe.MatchString(name) && !strings.Contains(name, parentReference)
}

// IsBookmarkName reports whether name is a safe bookmark name, such as pool/dataset#bookmark.
func IsBookmarkName(name string) bool {
	return bookmarkNameRe.MatchString(name) && !strings.Contains(name, parentReference)
}
