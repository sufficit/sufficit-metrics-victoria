package storage

import (
	"testing"
	"time"

	"github.com/VictoriaMetrics/VictoriaMetrics/lib/fs"
)

const testDayMs = 24 * 3600 * 1000

func TestRetentionFilterMergeNeeded(t *testing.T) {
	const now = int64(1_000) * testDayMs
	filters := []string{`{__name__="a"}:30d`, `{__name__="b"}:2y`}
	rfs, err := parseRetentionFilters(filters)
	if err != nil {
		t.Fatalf("unexpected error: %s", err)
	}
	s := &Storage{
		retentionMsecs:     365 * testDayMs,
		retentionFilters:   rfs,
		retentionFiltersID: getRetentionFiltersID(filters),
	}

	// minAge and maxAge are the ages in days for the oldest and the newest sample in the part.
	// appliedAge is the number of days passed since applying the filters.
	f := func(maxAge, minAge int64, id uint64, appliedAge int64, want bool) {
		t.Helper()
		ph := &partHeader{
			MinTimestamp:       now - maxAge*testDayMs,
			MaxTimestamp:       now - minAge*testDayMs,
			RetentionFiltersID: id,
		}
		if id != 0 {
			ph.RetentionFiltersTimestamp = now - appliedAge*testDayMs
		}
		if got := s.isRetentionFilterMergeNeeded(ph, now); got != want {
			t.Fatalf("unexpected result for part [%d..%d] days, id=%d, appliedAge=%d; got %v; want %v", maxAge, minAge, id, appliedAge, got, want)
		}
	}
	id := s.retentionFiltersID

	// Nothing is expired
	f(29, 5, 0, 0, false)
	// Less than the step is expired
	f(36, 10, 0, 0, false)
	// The step is expired
	f(37, 10, 0, 0, true)
	f(45, 15, 0, 0, true)
	// Already applied less than the step ago
	f(45, 15, id, 0, false)
	f(45, 15, id, 6, false)
	// Applied the step ago
	f(45, 15, id, 7, true)
	// Applied with another set of filters
	f(45, 15, id+1, 0, true)
	// Fully expired since the last run, while the step isn't reached
	f(50, 31, id, 3, true)
	// Fully expired and already applied
	f(80, 50, id, 5, false)
	f(80, 50, id, 0, false)
	// Fully expired short part
	f(32, 31, 0, 0, true)

	// No filters
	s.retentionFilters = nil
	f(80, 50, 0, 0, false)
}

func TestGetRetentionFiltersID(t *testing.T) {
	a, b := `{x="a"}:1d`, `{x="b"}:1d`
	if id := getRetentionFiltersID(nil); id != 0 {
		t.Fatalf("unexpected id for missing filters: %d", id)
	}
	id := getRetentionFiltersID([]string{a, b})
	if id == 0 || id != getRetentionFiltersID([]string{a, b}) {
		t.Fatalf("id must be stable and non-zero; got %d", id)
	}
	if id == getRetentionFiltersID([]string{b, a}) || id == getRetentionFiltersID([]string{a}) {
		t.Fatalf("id must depend on filters and their order")
	}
}

func testRetentionFilterRows(names []string, timestamp int64) []MetricRow {
	var mrs []MetricRow
	for _, name := range names {
		var mn MetricName
		mn.MetricGroup = []byte(name)
		mrs = append(mrs, MetricRow{MetricNameRaw: mn.marshalRaw(nil), Timestamp: timestamp, Value: 1})
	}
	return mrs
}

func testApplyRetentionFilters(t *testing.T, s *Storage) {
	t.Helper()
	ptws := s.tb.GetAllPartitions(nil)
	defer s.tb.PutPartitions(ptws)
	for _, ptw := range ptws {
		if err := ptw.pt.applyRetentionFilters(s.tb.stopCh); err != nil {
			t.Fatalf("unexpected error: %s", err)
		}
	}
}

func testCheckRetentionFilters(t *testing.T, s *Storage, wantRows, wantScheduled uint64) {
	t.Helper()
	var m Metrics
	s.UpdateMetrics(&m)
	if n := m.TableMetrics.TotalRowsCount(); n != wantRows {
		t.Fatalf("unexpected number of rows; got %d; want %d", n, wantRows)
	}
	if n := m.TableMetrics.ScheduledRetentionFiltersPartitions; n != wantScheduled {
		t.Fatalf("unexpected number of scheduled partitions; got %d; want %d", n, wantScheduled)
	}
	if n := m.TableMetrics.ScheduledRetentionFiltersPartitionsSize; (n > 0) != (wantScheduled > 0) {
		t.Fatalf("unexpected size of scheduled partitions: %d", n)
	}
}

func testPartPaths(s *Storage) map[string]bool {
	ptws := s.tb.GetAllPartitions(nil)
	defer s.tb.PutPartitions(ptws)
	paths := make(map[string]bool)
	for _, ptw := range ptws {
		pws := ptw.pt.GetParts(nil, true)
		for _, pw := range pws {
			paths[pw.p.path] = true
		}
		ptw.pt.PutParts(pws)
	}
	return paths
}

func TestRetentionFilterClosedMonth(t *testing.T) {
	path := t.Name()
	fs.MustRemoveDir(path)
	defer fs.MustRemoveDir(path)

	open := func(filters ...string) *Storage {
		return MustOpenStorage(path, OpenOptions{Retention: 12 * retention31Days, RetentionFilters: filters})
	}
	oldTimestamp := time.Now().Add(-70 * 24 * time.Hour).UnixMilli()

	// Write the data without retention filters.
	s := open()
	s.AddRows(testRetentionFilterRows([]string{"short", "medium", "long"}, oldTimestamp), defaultPrecisionBits)
	s.DebugFlush()
	s.MustClose()

	// Filters, which do not cover the data, mustn't cause merges.
	s = open(`{__name__="short"}:100d`)
	testCheckRetentionFilters(t, s, 3, 0)
	paths := testPartPaths(s)
	testApplyRetentionFilters(t, s)
	for p := range testPartPaths(s) {
		if !paths[p] {
			t.Fatalf("unexpected merge; new part: %q", p)
		}
	}
	s.MustClose()

	// The expired family is removed.
	s = open(`{__name__="short"}:30d`)
	testCheckRetentionFilters(t, s, 3, 1)
	testApplyRetentionFilters(t, s)
	testCheckRetentionFilters(t, s, 2, 0)
	paths = testPartPaths(s)
	s.MustClose()

	// The applied filters are remembered after the restart.
	s = open(`{__name__="short"}:30d`)
	testCheckRetentionFilters(t, s, 2, 0)
	testApplyRetentionFilters(t, s)
	for p := range testPartPaths(s) {
		if !paths[p] {
			t.Fatalf("unexpected repeated merge; new part: %q", p)
		}
	}
	s.MustClose()

	// Changed filters are applied to the existing data.
	s = open(`{__name__="short"}:30d`, `{__name__="medium"}:40d`)
	testCheckRetentionFilters(t, s, 2, 1)
	testApplyRetentionFilters(t, s)
	testCheckRetentionFilters(t, s, 1, 0)

	// Late samples are removed too.
	s.AddRows(testRetentionFilterRows([]string{"short"}, oldTimestamp), defaultPrecisionBits)
	s.MustClose()
	s = open(`{__name__="short"}:30d`, `{__name__="medium"}:40d`)
	testApplyRetentionFilters(t, s)
	testCheckRetentionFilters(t, s, 1, 0)

	// The storage without filters keeps working with the marked parts.
	s.MustClose()
	s = open()
	testCheckRetentionFilters(t, s, 1, 0)
	s.MustClose()
}

func TestRetentionFilterMergeFreeSpace(t *testing.T) {
	path := t.Name()
	fs.MustRemoveDir(path)
	defer fs.MustRemoveDir(path)

	opts := OpenOptions{Retention: 12 * retention31Days}
	s := MustOpenStorage(path, opts)
	s.AddRows(testRetentionFilterRows([]string{"short"}, time.Now().Add(-70*24*time.Hour).UnixMilli()), defaultPrecisionBits)
	s.MustClose()

	opts.RetentionFilters = []string{`{__name__="short"}:30d`}
	s = MustOpenStorage(path, opts)
	defer s.MustClose()
	ptws := s.tb.GetAllPartitions(nil)
	defer s.tb.PutPartitions(ptws)
	now := time.Now().UnixMilli()
	skippedTotal := 0
	for _, ptw := range ptws {
		pws, skipped := ptw.pt.getPartsForRetentionFilterMerge(now, 0)
		if len(pws) != 0 {
			t.Fatalf("unexpected parts selected without free space: %d", len(pws))
		}
		skippedTotal += skipped
	}
	if skippedTotal != 1 {
		t.Fatalf("unexpected number of skipped parts; got %d; want 1", skippedTotal)
	}
}

// Verifies that the background watcher cleans up closed months without explicit calls.
func TestRetentionFilterHistoricalMergeWatcher(t *testing.T) {
	path := t.Name()
	fs.MustRemoveDir(path)
	defer fs.MustRemoveDir(path)

	opts := OpenOptions{Retention: 12 * retention31Days}
	s := MustOpenStorage(path, opts)
	s.AddRows(testRetentionFilterRows([]string{"short", "long"}, time.Now().Add(-70*24*time.Hour).UnixMilli()), defaultPrecisionBits)
	s.MustClose()

	origInterval := finalDedupScheduleInterval
	SetFinalDedupScheduleInterval(100 * time.Millisecond)
	defer SetFinalDedupScheduleInterval(origInterval)

	opts.RetentionFilters = []string{`{__name__="short"}:30d`}
	s = MustOpenStorage(path, opts)
	defer s.MustClose()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var m Metrics
		s.UpdateMetrics(&m)
		n := m.TableMetrics.TotalRowsCount()
		if n == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("expired samples weren't removed; rows: %d", n)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
