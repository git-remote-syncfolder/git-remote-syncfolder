package folder

import (
	"io/fs"
	"syscall"
	"testing"
	"time"
)

// statInfo is a FileInfo whose Sys is st.
type statInfo struct{ st syscall.Stat_t }

func (i statInfo) Name() string       { return "file" }
func (i statInfo) Size() int64        { return 0 }
func (i statInfo) Mode() fs.FileMode  { return 0 }
func (i statInfo) ModTime() time.Time { return time.Time{} }
func (i statInfo) IsDir() bool        { return false }
func (i statInfo) Sys() any           { return &i.st }

// TestIsDatalessReadsTheFlag: only SF_DATALESS marks a file online-only.
func TestIsDatalessReadsTheFlag(t *testing.T) {
	if !isDataless("", statInfo{syscall.Stat_t{Flags: sfDataless | 0x60}}) {
		t.Error("SF_DATALESS not detected")
	}
	if isDataless("", statInfo{syscall.Stat_t{Flags: 0x60}}) {
		t.Error("other flags read as online-only")
	}
}
