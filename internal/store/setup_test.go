package store

import (
	"testing"
	"time"
)

// A failed install is remembered by its tool, the last one alone, until it is
// cleared (A128).
func TestInstallFailures(t *testing.T) {
	db := newTestDB(t)
	ctx := t.Context()
	if _, failed, err := db.InstallFailed(ctx, "go"); failed || err != nil {
		t.Fatalf("%v %v", failed, err)
	}
	at := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	for i, run := range []string{"run1", "run2"} {
		if err := db.RecordInstallFailure(ctx, run, "go", at.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	f, failed, err := db.InstallFailed(ctx, "go")
	if err != nil || !failed || f.RunID != "run2" || !f.At.Equal(at.Add(time.Hour)) {
		t.Errorf("%+v %v %v", f, failed, err)
	}
	if _, failed, _ := db.InstallFailed(ctx, "go-1.27"); failed {
		t.Error("another name failed with it")
	}
	for range 2 {
		if err := db.ClearInstallFailure(ctx, "go"); err != nil {
			t.Fatal(err)
		}
	}
	if _, failed, _ := db.InstallFailed(ctx, "go"); failed {
		t.Error("still failed after it was cleared")
	}
}
