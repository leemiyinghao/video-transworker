package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// Increment when a change affects which videos can be skipped.
const scanCacheVersion = 1

type fileStamp struct {
	Size       int64
	ModTime    int64
	Device     uint64
	Inode      uint64
	ChangeTime int64
}

type scanCache struct {
	Version int
	Config  string
	Files   map[string]fileStamp

	path  string
	dirty bool
}

func loadScanCache(conf *CliConfig) *scanCache {
	// Keep the key tied to effective settings, including environment overrides.
	options := *conf
	options.MaxConcurrency = 0
	settings, _ := json.Marshal(options)
	cache := &scanCache{Version: scanCacheVersion, Config: string(settings), Files: make(map[string]fileStamp)}
	if conf.configFile == "" {
		return cache
	}
	cache.path = conf.configFile + ".scan-cache.json"
	if data, err := os.ReadFile(cache.path); err == nil {
		var saved scanCache
		if json.Unmarshal(data, &saved) == nil && saved.Version == cache.Version &&
			saved.Config == cache.Config && saved.Files != nil {
			cache.Files = saved.Files
		}
	}
	return cache
}

func stampFile(path string) (string, fileStamp) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fileStamp{}
	}
	info, err := os.Stat(absolute)
	if err != nil || !info.Mode().IsRegular() {
		return "", fileStamp{}
	}
	stamp := fileStamp{Size: info.Size(), ModTime: info.ModTime().UnixNano()}
	stamp.addIdentity(info)
	return absolute, stamp
}

func (c *scanCache) record(path string, stamp fileStamp) {
	if existing, ok := c.Files[path]; path != "" && (!ok || existing != stamp) {
		c.Files[path] = stamp
		c.dirty = true
	}
}

func (c *scanCache) save() error {
	if !c.dirty || c.path == "" {
		return nil
	}
	file, err := os.CreateTemp(filepath.Dir(c.path), ".transworker-scan-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(c)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), c.path)
}
