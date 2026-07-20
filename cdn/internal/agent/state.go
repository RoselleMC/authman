package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (a *Agent) loadState() error {
	raw, err := os.ReadFile(filepath.Join(a.config.DataDir, "state.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &a.state); err != nil {
		return err
	}
	if a.state.CachedAssets == nil {
		a.state.CachedAssets = map[string]cachedAsset{}
	}
	if a.state.DeliveryAccesses == nil {
		a.state.DeliveryAccesses = map[string]deliveryAccess{}
	}
	return nil
}

func (a *Agent) markStateDirty() {
	select {
	case a.stateSaveTrigger <- struct{}{}:
	default:
	}
}

func (a *Agent) statePersistenceLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			a.persistState()
			return
		case <-a.stateSaveTrigger:
		}
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			a.persistState()
			return
		case <-timer.C:
		}
		a.persistState()
	}
}

func (a *Agent) persistState() {
	a.mu.Lock()
	err := a.saveStateLocked()
	a.mu.Unlock()
	if err != nil {
		a.logger.Warn("failed to persist CDN state", "error", err)
	}
}

func (a *Agent) saveStateLocked() error {
	raw, err := json.MarshalIndent(a.state, "", "  ")
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(a.config.DataDir, ".state-*.tmp")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(raw); err != nil {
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
	return os.Rename(tempPath, filepath.Join(a.config.DataDir, "state.json"))
}

func (a *Agent) verifyCachedState() {
	a.mu.Lock()
	defer a.mu.Unlock()
	changed := false
	for id, cached := range a.state.CachedAssets {
		path := a.cachePath(id)
		file, err := os.Open(path)
		if err != nil {
			delete(a.state.CachedAssets, id)
			changed = true
			continue
		}
		hash := sha256.New()
		written, copyErr := io.Copy(hash, file)
		file.Close()
		if copyErr != nil || written != cached.SizeBytes || !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), cached.SHA256) {
			_ = os.Remove(path)
			delete(a.state.CachedAssets, id)
			changed = true
		}
	}
	if changed {
		a.state.AppliedRevision = ""
		_ = a.saveStateLocked()
	}
}
