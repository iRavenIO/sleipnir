package log_test

import (
	"path/filepath"
	"testing"

	"github.com/iRavenIO/sleipnir/log"
	"github.com/iRavenIO/sleipnir/log/logtest"
)

func TestFileStoreIsAStore(t *testing.T) {
	dir := t.TempDir()
	logtest.Test(t, func(t *testing.T, run string) log.Store {
		t.Helper()
		open := log.CreateFile
		if there, _ := filepath.Glob(filepath.Join(dir, run+".jsonl")); len(there) > 0 {
			open = log.OpenFile
		}
		s, err := open(t.Context(), dir, run)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	})
}
