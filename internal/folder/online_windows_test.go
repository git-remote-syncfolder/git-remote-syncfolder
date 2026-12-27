package folder

import (
	"io/fs"
	"syscall"
	"testing"
	"time"
)

// attrInfo is a FileInfo with Windows file attributes.
type attrInfo struct {
	attributes uint32
	dir        bool
}

func (i attrInfo) Name() string       { return "file" }
func (i attrInfo) Size() int64        { return 0 }
func (i attrInfo) Mode() fs.FileMode  { return 0 }
func (i attrInfo) ModTime() time.Time { return time.Time{} }
func (i attrInfo) IsDir() bool        { return i.dir }
func (i attrInfo) Sys() any {
	return &syscall.Win32FileAttributeData{FileAttributes: i.attributes}
}

// TestIsDatalessReadsTheAttribute: only files that are recalled on access are
// online-only; a directory may keep the attribute after it was listed.
func TestIsDatalessReadsTheAttribute(t *testing.T) {
	const recall, archive = 0x400000, syscall.FILE_ATTRIBUTE_ARCHIVE
	for _, tc := range []struct {
		info attrInfo
		want bool
	}{
		{attrInfo{recall | archive, false}, true},
		{attrInfo{archive, false}, false},
		{attrInfo{recall, true}, false},
	} {
		if got := isDataless("", tc.info); got != tc.want {
			t.Errorf("isDataless(%+v) = %v", tc.info, got)
		}
	}
}
