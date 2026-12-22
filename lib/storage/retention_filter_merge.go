package storage

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/cespare/xxhash/v2"

	"github.com/VictoriaMetrics/VictoriaMetrics/lib/fs"
	"github.com/VictoriaMetrics/VictoriaMetrics/lib/logger"
)

// retentionFilterMergeStep is the minimum amount of newly expired time range in a part of a closed month
// needed for rewriting the part. It limits the number of times the same data is rewritten.
//
// The part is also rewritten as soon as its whole time range is expired for some of the retention filters.
const retentionFilterMergeStep = 7 * 24 * time.Hour

// getRetentionFiltersID returns non-zero identifier of the given retention filters.
//
// It changes when the filters or their order change, so the parts processed
// with the previous set of filters are re-evaluated.
func getRetentionFiltersID(specs []string) uint64 {
	if len(specs) == 0 {
		return 0
	}
	h := xxhash.New()
	for _, spec := range specs {
		fmt.Fprintf(h, "%d:%s", len(spec), spec)
	}
	return max(h.Sum64(), 1)
}

// isRetentionFilterMergeNeeded returns true if the part with the given ph may contain
// enough samples expired by retention filters at currentTimestamp.
func (s *Storage) isRetentionFilterMergeNeeded(ph *partHeader, currentTimestamp int64) bool {
	partEnd := ph.MaxTimestamp + 1
	clamp := func(deadline int64) int64 {
		return min(max(deadline, ph.MinTimestamp), partEnd)
	}
	for _, rf := range s.retentionFilters {
		if rf.retentionMs >= s.retentionMsecs {
			// The global retention is applied by dropping stale parts and partitions.
			continue
		}
		deadline := clamp(currentTimestamp - rf.retentionMs)
		appliedDeadline := ph.MinTimestamp
		if ph.RetentionFiltersID == s.retentionFiltersID {
			appliedDeadline = clamp(ph.RetentionFiltersTimestamp - rf.retentionMs)
		}
		if deadline <= appliedDeadline {
			continue
		}
		if deadline == partEnd || deadline-appliedDeadline >= retentionFilterMergeStep.Milliseconds() {
			return true
		}
	}
	return false
}

// getRetentionFiltersPendingBytesLocked returns the size of file parts, which need applying retention filters.
//
// It returns 0 for the current month, since it is processed by regular background merges.
func (pt *partition) getRetentionFiltersPendingBytesLocked(currentTimestamp int64) uint64 {
	if len(pt.s.retentionFilters) == 0 || pt.name == timestampToPartitionName(currentTimestamp) {
		return 0
	}
	n := uint64(0)
	for _, pws := range [][]*partWrapper{pt.smallParts, pt.bigParts} {
		for _, pw := range pws {
			if pt.s.isRetentionFilterMergeNeeded(&pw.p.ph, currentTimestamp) {
				n += pw.p.size
			}
		}
	}
	return n
}

// getPartsForRetentionFilterMerge returns file parts, which need applying retention filters.
//
// The total size of the returned parts doesn't exceed maxOutBytes. Smaller parts go first,
// so disk space is gradually released when there is no room for processing all the parts at once.
//
// The returned parts have isInMerge set. The second result is the number of parts skipped because of maxOutBytes.
func (pt *partition) getPartsForRetentionFilterMerge(currentTimestamp int64, maxOutBytes uint64) ([]*partWrapper, int) {
	pt.partsLock.Lock()
	defer pt.partsLock.Unlock()

	var candidates []*partWrapper
	for _, pws := range [][]*partWrapper{pt.smallParts, pt.bigParts} {
		for _, pw := range pws {
			if !pw.isInMerge && pt.s.isRetentionFilterMergeNeeded(&pw.p.ph, currentTimestamp) {
				candidates = append(candidates, pw)
			}
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].p.size < candidates[j].p.size
	})

	n := 0
	totalSize := uint64(0)
	for n < len(candidates) && totalSize+candidates[n].p.size <= maxOutBytes {
		totalSize += candidates[n].p.size
		candidates[n].isInMerge = true
		n++
	}
	return candidates[:n], len(candidates) - n
}

// applyRetentionFilters rewrites the parts of pt, which contain samples expired by retention filters.
//
// Background merges do not touch partitions for closed months, so expired samples
// would stay there until the global retention without this call.
func (pt *partition) applyRetentionFilters(stopCh <-chan struct{}) error {
	startTime := time.Now()

	// Leave the space reserved by -storage.minFreeDiskSpaceBytes in order to avoid switching to read-only mode.
	maxOutBytes := fs.MustGetFreeSpace(pt.bigPartsPath)
	maxOutBytes -= min(maxOutBytes, freeDiskSpaceLimitBytes)

	pws, skipped := pt.getPartsForRetentionFilterMerge(startTime.UnixMilli(), maxOutBytes)
	if skipped > 0 {
		logger.Warnf("postponing retention filters for %d parts at partition %q: not enough free disk space; available: %d bytes", skipped, pt.name, maxOutBytes)
	}
	if len(pws) == 0 {
		return nil
	}

	srcSize := getPartsSize(pws)
	rowsDeleted := pt.smallRowsDeleted.Load() + pt.bigRowsDeleted.Load()
	logger.Infof("applying retention filters to %d parts (%d bytes) at partition %q", len(pws), srcSize, pt.name)
	if err := pt.mergePartsToFiles(pws, stopCh, bigPartsConcurrencyCh, true); err != nil {
		if errors.Is(err, errForciblyStopped) {
			return nil
		}
		return fmt.Errorf("cannot apply retention filters to %d parts at partition %q: %w", len(pws), pt.name, err)
	}
	rowsDeleted = pt.smallRowsDeleted.Load() + pt.bigRowsDeleted.Load() - rowsDeleted
	logger.Infof("applied retention filters at partition %q in %.3f seconds; deleted rows: %d", pt.name, time.Since(startTime).Seconds(), rowsDeleted)
	return nil
}
