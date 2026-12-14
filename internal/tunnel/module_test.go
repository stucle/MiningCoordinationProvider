package tunnel

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestTailLogFiltersByAlias(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tunnel.log")
	content := "n=1 alias=dev\nn=2 alias=dev2\nn=3 alias=dev x=1\nn=4 alias=uat\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := tailLog(path, "dev", 1)
	if err != nil || !slices.Equal(got, []string{"n=3 alias=dev x=1"}) {
		t.Errorf("got %v err %v", got, err)
	}
	if all, err := tailLog(path, "", 10); err != nil || len(all) != 4 {
		t.Errorf("got %v err %v", all, err)
	}
}
