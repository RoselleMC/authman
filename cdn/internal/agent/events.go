package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const (
	maxPendingDeliveryEvents = 10000
	eventLogCompactThreshold = int64(4 * 1024 * 1024)
)

type queuedDeliveryEvent struct {
	Event      deliveryEvent
	NextOffset int64
}

func (a *Agent) enqueueEvent(event deliveryEvent) {
	a.eventMu.Lock()
	dropped := false
	if len(a.pendingEvents) >= maxPendingDeliveryEvents {
		if err := a.advanceEventQueueLocked(); err != nil {
			a.eventMu.Unlock()
			a.logger.Warn("failed to make room in CDN delivery event queue", "error", err)
			return
		}
		dropped = true
	}
	err := a.appendEventLocked(event)
	a.eventMu.Unlock()
	if dropped {
		a.logger.Warn("CDN delivery event queue reached its limit; dropped the oldest event")
	}
	if err != nil {
		a.logger.Warn("failed to persist CDN delivery event", "delivery_id", event.DeliveryID, "error", err)
		return
	}
	a.wakeEvents()
}

func (a *Agent) wakeEvents() {
	select {
	case a.eventWake <- struct{}{}:
	default:
	}
}

func (a *Agent) eventLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.eventWake:
		case <-time.After(10 * time.Second):
		}
		for {
			a.eventMu.Lock()
			if len(a.pendingEvents) == 0 {
				a.eventMu.Unlock()
				break
			}
			event := a.pendingEvents[0].Event
			a.eventMu.Unlock()
			if !a.isAuthenticated() {
				break
			}
			requestCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			status, err := a.coreJSON(requestCtx, http.MethodPost, "/api/node/cdn/deliveries/events", event, &struct{}{})
			cancel()
			if err != nil || deliveryEventResponseIsTransient(status) {
				if err == nil {
					err = fmt.Errorf("Core returned HTTP %d", status)
				}
				a.logger.Debug("failed to report CDN delivery event", "delivery_id", event.DeliveryID, "status", event.Status, "error", err)
				break
			}
			if status < 200 || status >= 300 {
				a.logger.Warn("discarding CDN delivery event rejected by Core", "delivery_id", event.DeliveryID, "status", event.Status, "http_status", status)
			}
			a.eventMu.Lock()
			advanceErr := a.advanceEventQueueLocked()
			a.eventMu.Unlock()
			if advanceErr != nil {
				a.logger.Warn("failed to persist delivered CDN event queue position", "error", advanceErr)
				break
			}
		}
	}
}

func deliveryEventResponseIsTransient(status int) bool {
	return status < 200 || status >= 500 || status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests
}

func (a *Agent) loadEventQueue() error {
	a.eventMu.Lock()
	defer a.eventMu.Unlock()
	logPath := a.eventLogPath()
	file, err := os.Open(logPath)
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
	offset := int64(0)
	if raw, readErr := os.ReadFile(a.eventOffsetPath()); readErr == nil {
		if parsed, parseErr := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, 64); parseErr == nil && parsed >= 0 && parsed <= info.Size() {
			offset = parsed
		}
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	reader := bufio.NewReader(file)
	position := offset
	malformed := false
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			position += int64(len(line))
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var event deliveryEvent
				if err := json.Unmarshal(trimmed, &event); err != nil {
					malformed = true
				} else {
					a.pendingEvents = append(a.pendingEvents, queuedDeliveryEvent{Event: event, NextOffset: position})
				}
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return readErr
		}
	}
	a.eventLogOffset = offset
	if len(a.pendingEvents) > maxPendingDeliveryEvents {
		a.pendingEvents = append([]queuedDeliveryEvent(nil), a.pendingEvents[len(a.pendingEvents)-maxPendingDeliveryEvents:]...)
		malformed = true
	}
	if malformed {
		return a.compactEventLogLocked()
	}
	return nil
}

func (a *Agent) migrateLegacyEvents() error {
	a.mu.RLock()
	legacy := append([]deliveryEvent(nil), a.state.PendingEvents...)
	a.mu.RUnlock()
	if len(legacy) == 0 {
		return nil
	}
	a.eventMu.Lock()
	for _, event := range legacy {
		if err := a.appendEventLocked(event); err != nil {
			a.eventMu.Unlock()
			return err
		}
	}
	a.eventMu.Unlock()
	a.mu.Lock()
	a.state.PendingEvents = nil
	err := a.saveStateLocked()
	a.mu.Unlock()
	return err
}

func (a *Agent) appendEventLocked(event deliveryEvent) error {
	raw, err := json.Marshal(event)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	file, err := os.OpenFile(a.eventLogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return err
	}
	if _, err := file.Write(raw); err != nil {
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
	a.pendingEvents = append(a.pendingEvents, queuedDeliveryEvent{Event: event, NextOffset: info.Size() + int64(len(raw))})
	return nil
}

func (a *Agent) advanceEventQueueLocked() error {
	if len(a.pendingEvents) == 0 {
		return nil
	}
	next := a.pendingEvents[0].NextOffset
	a.eventAckedBytes += next - a.eventLogOffset
	a.eventLogOffset = next
	a.pendingEvents = a.pendingEvents[1:]
	if err := a.persistEventOffsetLocked(); err != nil {
		return err
	}
	if a.eventAckedBytes >= eventLogCompactThreshold {
		return a.compactEventLogLocked()
	}
	return nil
}

func (a *Agent) persistEventOffsetLocked() error {
	temp, err := os.CreateTemp(a.config.DataDir, ".events-offset-*.tmp")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return err
	}
	if _, err := fmt.Fprintf(temp, "%d\n", a.eventLogOffset); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, a.eventOffsetPath())
}

func (a *Agent) compactEventLogLocked() error {
	temp, err := os.CreateTemp(a.config.DataDir, ".events-*.tmp")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return err
	}
	position := int64(0)
	for index := range a.pendingEvents {
		raw, err := json.Marshal(a.pendingEvents[index].Event)
		if err != nil {
			temp.Close()
			return err
		}
		raw = append(raw, '\n')
		if _, err := temp.Write(raw); err != nil {
			temp.Close()
			return err
		}
		position += int64(len(raw))
		a.pendingEvents[index].NextOffset = position
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempPath, a.eventLogPath()); err != nil {
		return err
	}
	a.eventLogOffset = 0
	a.eventAckedBytes = 0
	return a.persistEventOffsetLocked()
}

func (a *Agent) eventLogPath() string {
	return filepath.Join(a.config.DataDir, "delivery-events.jsonl")
}

func (a *Agent) eventOffsetPath() string {
	return filepath.Join(a.config.DataDir, "delivery-events.offset")
}
