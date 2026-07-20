package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"time"
)

const deliveryAccessLogCompactThreshold = int64(16 * 1024 * 1024)

type deliveryAccessRecord struct {
	DeliveryID string         `json:"delivery_id"`
	Access     deliveryAccess `json:"access"`
}

func (a *Agent) loadDeliveryAccesses() error {
	a.accessMu.Lock()
	defer a.accessMu.Unlock()
	file, err := os.Open(a.deliveryAccessLogPath())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	a.accessLogBytes = info.Size()
	a.accessCompactAt = max(deliveryAccessLogCompactThreshold, a.accessLogBytes+deliveryAccessLogCompactThreshold)
	reader := bufio.NewReader(file)
	malformed := false
	for {
		line, readErr := reader.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			var record deliveryAccessRecord
			if err := json.Unmarshal(trimmed, &record); err != nil || record.DeliveryID == "" {
				malformed = true
			} else {
				record.Access.Ranges = mergeDeliveryRanges(record.Access.Ranges)
				a.deliveryAccesses[record.DeliveryID] = record.Access
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return readErr
		}
	}
	a.pruneDeliveryAccessesLocked(time.Now())
	if malformed || a.accessLogBytes >= deliveryAccessLogCompactThreshold {
		return a.compactDeliveryAccessLogLocked()
	}
	return nil
}

func (a *Agent) migrateLegacyDeliveryAccesses() error {
	a.mu.RLock()
	legacy := make(map[string]deliveryAccess, len(a.state.DeliveryAccesses))
	for id, access := range a.state.DeliveryAccesses {
		legacy[id] = access
	}
	a.mu.RUnlock()
	if len(legacy) == 0 {
		return nil
	}
	a.accessMu.Lock()
	for id, access := range legacy {
		if _, exists := a.deliveryAccesses[id]; !exists {
			a.deliveryAccesses[id] = access
		}
	}
	err := a.compactDeliveryAccessLogLocked()
	a.accessMu.Unlock()
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.state.DeliveryAccesses = nil
	err = a.saveStateLocked()
	a.mu.Unlock()
	return err
}

func (a *Agent) appendDeliveryAccessLocked(id string, access deliveryAccess) error {
	record, err := json.Marshal(deliveryAccessRecord{DeliveryID: id, Access: access})
	if err != nil {
		return err
	}
	record = append(record, '\n')
	file, err := os.OpenFile(a.deliveryAccessLogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(record); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	a.accessLogBytes += int64(len(record))
	if a.accessCompactAt == 0 {
		a.accessCompactAt = deliveryAccessLogCompactThreshold
	}
	if a.accessLogBytes >= a.accessCompactAt {
		return a.compactDeliveryAccessLogLocked()
	}
	return nil
}

func (a *Agent) compactDeliveryAccessLogLocked() error {
	a.pruneDeliveryAccessesLocked(time.Now())
	temp, err := os.CreateTemp(a.config.DataDir, ".delivery-access-*.tmp")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return err
	}
	written := int64(0)
	for id, access := range a.deliveryAccesses {
		record, err := json.Marshal(deliveryAccessRecord{DeliveryID: id, Access: access})
		if err != nil {
			temp.Close()
			return err
		}
		record = append(record, '\n')
		if _, err := temp.Write(record); err != nil {
			temp.Close()
			return err
		}
		written += int64(len(record))
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempPath, a.deliveryAccessLogPath()); err != nil {
		return err
	}
	a.accessLogBytes = written
	a.accessCompactAt = max(deliveryAccessLogCompactThreshold, written+deliveryAccessLogCompactThreshold)
	return nil
}

func (a *Agent) pruneDeliveryAccessesLocked(now time.Time) {
	for id, access := range a.deliveryAccesses {
		if access.ExpiresAt <= now.Unix() {
			delete(a.deliveryAccesses, id)
		}
	}
}

func (a *Agent) deliveryAccessLogPath() string {
	return filepath.Join(a.config.DataDir, "delivery-access.jsonl")
}
