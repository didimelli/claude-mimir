package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	cacheMax = 1000
	cacheTTL = 7 * 24 * time.Hour
)

// cacheKey covers everything that can turn a risk into a non-risk, except the recent prompts, which change on every
// call. It is keyed with the API key so an agent that can write the cache file still cannot forge an entry.
func cacheKey(cfg config, in hookInput, f *facts, tc transcriptCtx, p policy) string {
	h := hmac.New(sha256.New, []byte(cfg.apiKey))
	for _, s := range append([]string{in.ToolName, compact(in.ToolInput), in.Cwd, in.AgentType, f.String(), tc.task}, tc.calls...) {
		h.Write([]byte(s + "\x00"))
	}
	for _, q := range riskQuestions(p) {
		h.Write([]byte(q.text + "\x00"))
	}
	h.Write([]byte(strings.Join(p.env, "\x00")))
	return hex.EncodeToString(h.Sum(nil))
}

func cachePath(cfg config, session string) string {
	return filepath.Join(cfg.cacheDir, filepath.Base(session)+".json")
}

// cacheKeys reads a session's keys; a missing or unreadable file is an empty cache.
func cacheKeys(cfg config, session string) []string {
	var keys []string
	data, err := os.ReadFile(cachePath(cfg, session))
	if err != nil || json.Unmarshal(data, &keys) != nil {
		return nil
	}
	return keys
}

func cacheHit(cfg config, session, key string) bool {
	return cfg.cacheDir != "" && session != "" && slices.Contains(cacheKeys(cfg, session), key)
}

// cacheStore writes through a temp file and rename, so parallel hooks of one session never leave a torn file; one
// of two racing stores may be lost, which only costs a later SystemOne call.
func cacheStore(cfg config, session, key string) {
	if cfg.cacheDir == "" || session == "" || os.MkdirAll(cfg.cacheDir, 0o700) != nil {
		return
	}
	keys := append(slices.DeleteFunc(cacheKeys(cfg, session), func(k string) bool { return k == key }), key)
	if len(keys) > cacheMax {
		keys = keys[len(keys)-cacheMax:]
	}
	data, _ := json.Marshal(keys)
	tmp, err := os.CreateTemp(cfg.cacheDir, ".tmp-*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(data)
	if tmp.Close() != nil || werr != nil || os.Rename(tmp.Name(), cachePath(cfg, session)) != nil {
		_ = os.Remove(tmp.Name())
		return
	}
	entries, _ := os.ReadDir(cfg.cacheDir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > cacheTTL {
			_ = os.Remove(filepath.Join(cfg.cacheDir, e.Name()))
		}
	}
}
