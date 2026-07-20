package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	errDeliveryAtCapacity = errors.New("CDN node is at capacity")
	errDeliveryReplay     = errors.New("download ticket was already used")
)

const maxDeliveryAttempts = 8

func (a *Agent) handleHealth(w http.ResponseWriter, r *http.Request) {
	a.writeHealth(w, r, false)
}

func (a *Agent) handleReady(w http.ResponseWriter, r *http.Request) {
	a.writeHealth(w, r, true)
}

func (a *Agent) writeHealth(w http.ResponseWriter, r *http.Request, requireReady bool) {
	a.mu.RLock()
	ready := a.authenticated && a.runtime.ServingEnabled && a.nodeID != "" && a.state.AppliedRevision != "" && a.state.AppliedRevision == a.desiredManifest.Revision && a.lastSyncError == ""
	nodeID := a.nodeID
	revision := a.state.AppliedRevision
	a.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	status := http.StatusOK
	if requireReady && !ready {
		status = http.StatusServiceUnavailable
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return
	}
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"status":"ok","ready":%t,"node_id":%q,"manifest_revision":%q}`, ready, nodeID, revision)
}

func (a *Agent) handleResourcePack(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/resource-packs/"), "/"), "/")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
		http.NotFound(w, r)
		return
	}
	assetID := parts[0]
	ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	a.mu.RLock()
	nodeID := a.nodeID
	publicKey := append([]byte(nil), a.verifyKey...)
	authenticated := a.authenticated
	runtime := a.runtime
	desired, desiredOK := desiredAssetByID(a.desiredManifest, assetID)
	cached, cachedOK := a.state.CachedAssets[assetID]
	a.mu.RUnlock()
	if !authenticated || !runtime.ServingEnabled || nodeID == "" {
		http.Error(w, "CDN node is not ready", http.StatusServiceUnavailable)
		return
	}
	claims, err := VerifyTicket(ticket, publicKey, nodeID, assetID, time.Now())
	if err != nil {
		http.Error(w, "invalid or expired download ticket", http.StatusForbidden)
		return
	}
	if !desiredOK || !cachedOK || !strings.EqualFold(desired.SHA256, cached.SHA256) || desired.SizeBytes != cached.SizeBytes {
		http.Error(w, "resource pack is not cached", http.StatusServiceUnavailable)
		return
	}
	file, err := os.Open(a.cachePath(assetID))
	if err != nil {
		http.Error(w, "resource pack is unavailable", http.StatusServiceUnavailable)
		return
	}
	defer file.Close()
	start, length, partial, err := parseSingleRange(r.Header.Get("Range"), cached.SizeBytes)
	if err != nil {
		w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(cached.SizeBytes, 10))
		http.Error(w, "invalid byte range", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if r.Method == http.MethodGet {
		if err := a.beginDelivery(claims.DeliveryID, claims.ExpiresAt, runtime.MaxConcurrentTransfers); err != nil {
			if errors.Is(err, errDeliveryReplay) {
				http.Error(w, "download ticket was already used", http.StatusForbidden)
			} else {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
			}
			return
		}
	}
	w.Header().Set("Content-Type", desired.ContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", `"`+cached.SHA256+`"`)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	if partial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, cached.SizeBytes))
		w.WriteHeader(http.StatusPartialContent)
	}
	if r.Method == http.MethodHead {
		return
	}
	finished := false
	var delivered int64
	defer func() {
		if !finished {
			_ = a.finishDelivery(claims.DeliveryID, claims.ExpiresAt, start, delivered, cached.SizeBytes)
		}
	}()
	a.enqueueEvent(deliveryEvent{DeliveryID: claims.DeliveryID, Status: "started"})
	reader := io.NewSectionReader(file, start, length)
	written, copyErr := a.copyRateLimited(r.Context(), w, reader, runtime, length)
	delivered = written
	if copyErr != nil || written != length {
		message := "client disconnected before resource pack completed"
		if copyErr != nil {
			message = copyErr.Error()
		}
		access := a.finishDelivery(claims.DeliveryID, claims.ExpiresAt, start, written, cached.SizeBytes)
		finished = true
		covered := deliveryCoveredBytes(access.Ranges)
		if access.Consumed {
			a.recordTransferResult(true)
			a.enqueueEvent(deliveryEvent{DeliveryID: claims.DeliveryID, Status: "completed", BytesDelivered: covered})
		} else if access.Attempts >= maxDeliveryAttempts {
			a.recordTransferResult(false)
			a.enqueueEvent(deliveryEvent{DeliveryID: claims.DeliveryID, Status: "failed", BytesDelivered: covered, Error: truncate(message, 2000)})
		} else {
			a.enqueueEvent(deliveryEvent{DeliveryID: claims.DeliveryID, Status: "progress", BytesDelivered: covered, Error: truncate(message, 2000)})
		}
		return
	}
	access := a.finishDelivery(claims.DeliveryID, claims.ExpiresAt, start, written, cached.SizeBytes)
	finished = true
	covered := deliveryCoveredBytes(access.Ranges)
	if access.Consumed {
		a.recordTransferResult(true)
		a.enqueueEvent(deliveryEvent{DeliveryID: claims.DeliveryID, Status: "completed", BytesDelivered: covered})
	} else {
		a.enqueueEvent(deliveryEvent{DeliveryID: claims.DeliveryID, Status: "progress", BytesDelivered: covered})
	}
}

func desiredAssetByID(manifest Manifest, id string) (ManifestAsset, bool) {
	for _, asset := range manifest.Assets {
		if asset.ID == id {
			return asset, true
		}
	}
	return ManifestAsset{}, false
}

func parseSingleRange(raw string, size int64) (int64, int64, bool, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, size, false, nil
	}
	if !strings.HasPrefix(raw, "bytes=") || strings.Contains(raw, ",") {
		return 0, 0, false, fmt.Errorf("unsupported range")
	}
	value := strings.TrimSpace(strings.TrimPrefix(raw, "bytes="))
	left, right, ok := strings.Cut(value, "-")
	if !ok {
		return 0, 0, false, fmt.Errorf("invalid range")
	}
	if left == "" {
		suffix, err := strconv.ParseInt(right, 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, false, fmt.Errorf("invalid suffix range")
		}
		if suffix > size {
			suffix = size
		}
		return size - suffix, suffix, true, nil
	}
	start, err := strconv.ParseInt(left, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false, fmt.Errorf("invalid range start")
	}
	end := size - 1
	if right != "" {
		end, err = strconv.ParseInt(right, 10, 64)
		if err != nil || end < start {
			return 0, 0, false, fmt.Errorf("invalid range end")
		}
		if end >= size {
			end = size - 1
		}
	}
	return start, end - start + 1, true, nil
}

func (a *Agent) beginDelivery(id string, expiresAt int64, maxConcurrent int) error {
	a.accessMu.Lock()
	a.pruneDeliveryAccessesLocked(time.Now())
	if _, exists := a.activeDeliveries[id]; exists {
		a.accessMu.Unlock()
		return errDeliveryReplay
	}
	if maxConcurrent > 0 && len(a.activeDeliveries) >= maxConcurrent {
		a.accessMu.Unlock()
		return errDeliveryAtCapacity
	}
	previous, existed := a.deliveryAccesses[id]
	if previous.Consumed || previous.Attempts >= maxDeliveryAttempts {
		a.accessMu.Unlock()
		return errDeliveryReplay
	}
	access := previous
	access.ExpiresAt = expiresAt
	access.Attempts++
	a.deliveryAccesses[id] = access
	a.activeDeliveries[id] = struct{}{}
	if err := a.appendDeliveryAccessLocked(id, access); err != nil {
		delete(a.activeDeliveries, id)
		if existed {
			a.deliveryAccesses[id] = previous
		} else {
			delete(a.deliveryAccesses, id)
		}
		a.accessMu.Unlock()
		return fmt.Errorf("failed to persist download ticket state: %w", err)
	}
	a.accessMu.Unlock()
	a.triggerHeartbeat()
	return nil
}

func (a *Agent) finishDelivery(id string, expiresAt int64, start int64, delivered int64, assetSize int64) deliveryAccess {
	a.accessMu.Lock()
	delete(a.activeDeliveries, id)
	access := a.deliveryAccesses[id]
	access.ExpiresAt = expiresAt
	if delivered > 0 && assetSize > 0 {
		end := min(start+delivered, assetSize)
		if start >= 0 && start < end {
			access.Ranges = mergeDeliveryRanges(append(access.Ranges, deliveryByteRange{Start: start, End: end}))
			access.Consumed = deliveryRangesCoverAsset(access.Ranges, assetSize)
		}
	}
	a.deliveryAccesses[id] = access
	saveErr := a.appendDeliveryAccessLocked(id, access)
	a.accessMu.Unlock()
	if saveErr != nil {
		a.logger.Warn("failed to persist download ticket completion", "delivery_id", id, "error", saveErr)
	}
	a.triggerHeartbeat()
	return access
}

func mergeDeliveryRanges(ranges []deliveryByteRange) []deliveryByteRange {
	if len(ranges) == 0 {
		return nil
	}
	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i].Start == ranges[j].Start {
			return ranges[i].End < ranges[j].End
		}
		return ranges[i].Start < ranges[j].Start
	})
	merged := make([]deliveryByteRange, 0, len(ranges))
	for _, current := range ranges {
		if current.End <= current.Start {
			continue
		}
		if len(merged) == 0 || current.Start > merged[len(merged)-1].End {
			merged = append(merged, current)
			continue
		}
		if current.End > merged[len(merged)-1].End {
			merged[len(merged)-1].End = current.End
		}
	}
	return merged
}

func deliveryRangesCoverAsset(ranges []deliveryByteRange, assetSize int64) bool {
	return assetSize > 0 && len(ranges) == 1 && ranges[0].Start == 0 && ranges[0].End >= assetSize
}

func deliveryCoveredBytes(ranges []deliveryByteRange) int64 {
	var total int64
	for _, current := range ranges {
		if current.End > current.Start {
			total += current.End - current.Start
		}
	}
	return total
}

func (a *Agent) recordTransferResult(success bool) {
	a.mu.Lock()
	if success {
		a.state.CompletedTransfers++
	} else {
		a.state.FailedTransfers++
	}
	a.mu.Unlock()
	a.markStateDirty()
}

func (a *Agent) copyRateLimited(ctx context.Context, destination io.Writer, source io.Reader, runtime RuntimeConfig, expected int64) (int64, error) {
	buffer := make([]byte, 64*1024)
	var written int64
	localNext := time.Time{}
	for written < expected {
		readSize := len(buffer)
		if remaining := expected - written; remaining < int64(readSize) {
			readSize = int(remaining)
		}
		n, readErr := source.Read(buffer[:readSize])
		if n > 0 {
			if err := a.waitBandwidth(ctx, n, runtime.MaxBandwidthMbps, &a.globalBandwidthNext); err != nil {
				return written, err
			}
			if err := waitLocalBandwidth(ctx, n, runtime.PerTransferBandwidthMbps, &localNext); err != nil {
				return written, err
			}
			out, writeErr := destination.Write(buffer[:n])
			written += int64(out)
			a.recordEgress(int64(out))
			if writeErr != nil {
				return written, writeErr
			}
			if out != n {
				return written, io.ErrShortWrite
			}
		}
		if readErr != nil {
			if readErr == io.EOF && written == expected {
				return written, nil
			}
			return written, readErr
		}
	}
	return written, nil
}

func (a *Agent) waitBandwidth(ctx context.Context, bytes int, mbps float64, next *time.Time) error {
	if mbps <= 0 || bytes <= 0 {
		return nil
	}
	bytesPerSecond := mbps * 1000 * 1000 / 8
	duration := time.Duration(float64(bytes) / bytesPerSecond * float64(time.Second))
	a.bandwidthMu.Lock()
	now := time.Now()
	start := now
	if next.After(now) {
		start = *next
	}
	*next = start.Add(duration)
	a.bandwidthMu.Unlock()
	return waitUntil(ctx, start)
}

func waitLocalBandwidth(ctx context.Context, bytes int, mbps float64, next *time.Time) error {
	if mbps <= 0 || bytes <= 0 {
		return nil
	}
	bytesPerSecond := mbps * 1000 * 1000 / 8
	duration := time.Duration(float64(bytes) / bytesPerSecond * float64(time.Second))
	now := time.Now()
	start := now
	if next.After(now) {
		start = *next
	}
	*next = start.Add(duration)
	return waitUntil(ctx, start)
}

func waitUntil(ctx context.Context, target time.Time) error {
	delay := time.Until(target)
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (a *Agent) recordEgress(bytes int64) {
	a.egressMu.Lock()
	if a.egressWindowStarted.IsZero() {
		a.egressWindowStarted = time.Now()
	}
	a.egressWindowBytes += bytes
	a.egressMu.Unlock()
}
