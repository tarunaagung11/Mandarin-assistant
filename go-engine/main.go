package main

import (
	"crypto/md5"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type PinyinSyllable struct {
	Text string `json:"text"`
	Tone int    `json:"tone"`
}

type TranslationResult struct {
	SourceText       string           `json:"sourceText"`
	DetectedLanguage string           `json:"detectedLanguage"`
	Hanzi            string           `json:"hanzi"`
	Pinyin           string           `json:"pinyin"`
	Syllables        []PinyinSyllable `json:"syllables"`
	Error            string           `json:"error,omitempty"`
}

type VocabItem struct {
	ID         string `json:"id"`
	SourceText string `json:"sourceText"`
	SourceLang string `json:"sourceLang"`
	Hanzi      string `json:"hanzi"`
	Pinyin     string `json:"pinyin"`
	SavedAt    string `json:"savedAt"`
}

type Engine struct {
	httpClient   *http.Client
	cacheMu      sync.RWMutex
	cache        map[string]TranslationResult
	vocabMu      sync.Mutex
	vocabPath    string
	settingsMu   sync.RWMutex
	settingsPath string
	settings     AudioSettings
	audioDir     string
	mic          *MicRecorder
	player       *AudioPlayer
}

func NewEngine() *Engine {
	audioDir := filepath.Join(os.TempDir(), "MandarinAssistant", "audio")
	_ = os.MkdirAll(audioDir, 0755)
	pruneAudioCache(audioDir, 40)

	vocabDir := resolveVocabDir()
	_ = os.MkdirAll(vocabDir, 0755)

	transport := &http.Transport{
		TLSNextProto: make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
	}

	settingsPath := filepath.Join(vocabDir, "settings.json")

	return &Engine{
		httpClient: &http.Client{
			Timeout:   8 * time.Second,
			Transport: transport,
		},
		cache:        make(map[string]TranslationResult),
		vocabPath:    filepath.Join(vocabDir, "vocab.json"),
		settingsPath: settingsPath,
		settings:     loadAudioSettings(settingsPath),
		audioDir:     audioDir,
		mic:          NewMicRecorder(),
		player:       NewAudioPlayer(),
	}
}

func resolveVocabDir() string {
	if appData, err := os.UserConfigDir(); err == nil && appData != "" {
		dir := filepath.Join(appData, "MandarinAssistant")
		if err := os.MkdirAll(dir, 0755); err == nil {
			return dir
		}
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Join(filepath.Dir(exe), "data")
		if err := os.MkdirAll(dir, 0755); err == nil {
			return dir
		}
	}
	return filepath.Join(os.TempDir(), "MandarinAssistant")
}

func withCORS(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Private-Network", "true")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func cleanInput(raw string) string {
	s := strings.ReplaceAll(raw, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > 300 {
		s = string(runes[:300])
	}
	return strings.TrimSpace(s)
}

func normalizeLang(code string) string {
	l := strings.ToLower(strings.TrimSpace(code))
	switch {
	case l == "id" || l == "ms":
		return "ID"
	case l == "en":
		return "EN"
	case strings.HasPrefix(l, "zh"):
		return "ZH"
	case l == "":
		return "AUTO"
	default:
		return strings.ToUpper(l)
	}
}

func detectTone(syllable string) int {
	for _, r := range syllable {
		switch r {
		case 'ā', 'ē', 'ī', 'ō', 'ū', 'ǖ', 'Ā', 'Ē', 'Ī', 'Ō', 'Ū', 'Ǖ':
			return 1
		case 'á', 'é', 'í', 'ó', 'ú', 'ǘ', 'Á', 'É', 'Í', 'Ó', 'Ú', 'Ǘ':
			return 2
		case 'ǎ', 'ě', 'ǐ', 'ǒ', 'ǔ', 'ǚ', 'Ǎ', 'Ě', 'Ǐ', 'Ǒ', 'Ǔ', 'Ǚ':
			return 3
		case 'à', 'è', 'ì', 'ò', 'ù', 'ǜ', 'À', 'È', 'Ì', 'Ò', 'Ù', 'Ǜ':
			return 4
		}
	}
	return 0
}

func parsePinyinSyllables(pinyin string) []PinyinSyllable {
	tokens := strings.Fields(pinyin)
	out := make([]PinyinSyllable, 0, len(tokens))
	for _, tok := range tokens {
		out = append(out, PinyinSyllable{
			Text: tok,
			Tone: detectTone(tok),
		})
	}
	return out
}

func (e *Engine) Translate(text, sourceLang string) TranslationResult {
	clean := cleanInput(text)
	if clean == "" {
		return TranslationResult{Error: "Teks kosong."}
	}
	if sourceLang == "" {
		sourceLang = "auto"
	}

	cacheKey := strings.ToLower(sourceLang + "|" + clean)
	e.cacheMu.RLock()
	if cached, ok := e.cache[cacheKey]; ok {
		e.cacheMu.RUnlock()
		return cached
	}
	e.cacheMu.RUnlock()

	endpoints := []string{
		fmt.Sprintf("https://translate.googleapis.com/translate_a/single?client=gtx&sl=%s&tl=zh-CN&dt=t&dt=rm&q=%s",
			url.QueryEscape(sourceLang), url.QueryEscape(clean)),
		fmt.Sprintf("https://clients5.google.com/translate_a/single?client=gtx&sl=%s&tl=zh-CN&dt=t&dt=rm&q=%s",
			url.QueryEscape(sourceLang), url.QueryEscape(clean)),
	}

	var body []byte
	var lastStatus int
	var lastErr error
	for _, endpoint := range endpoints {
		req, err := http.NewRequest(http.MethodGet, endpoint, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64)")
		req.Header.Set("Accept", "*/*")

		resp, err := e.httpClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		b, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		lastStatus = resp.StatusCode
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode == http.StatusOK {
			body = b
			break
		}
	}

	if len(body) == 0 {
		if lastErr != nil {
			return TranslationResult{
				SourceText: clean,
				Error:      "Gagal menerjemahkan (periksa koneksi internet): " + lastErr.Error(),
			}
		}
		return TranslationResult{
			SourceText: clean,
			Error:      fmt.Sprintf("Server terjemahan sedang sibuk (HTTP %d), coba lagi sebentar.", lastStatus),
		}
	}

	var root []interface{}
	if err := json.Unmarshal(body, &root); err != nil {
		return TranslationResult{SourceText: clean, Error: fmt.Sprintf("Format respons tidak valid (HTTP %d): %v", lastStatus, err)}
	}

	var hanziBuf strings.Builder
	var pinyinBuf strings.Builder
	detectedLang := "auto"

	if len(root) > 0 {
		if sentences, ok := root[0].([]interface{}); ok {
			for _, item := range sentences {
				seg, ok := item.([]interface{})
				if !ok {
					continue
				}
				if len(seg) >= 2 {
					if t, ok1 := seg[0].(string); ok1 {
						if _, ok2 := seg[1].(string); ok2 {
							hanziBuf.WriteString(t)
							continue
						}
					}
				}
				if len(seg) >= 3 && seg[0] == nil {
					if py, ok := seg[2].(string); ok && py != "" {
						if pinyinBuf.Len() > 0 {
							pinyinBuf.WriteString(" ")
						}
						pinyinBuf.WriteString(py)
					}
				}
			}
		}
	}

	if len(root) > 2 {
		if lang, ok := root[2].(string); ok {
			detectedLang = lang
		}
	}

	hanzi := strings.TrimSpace(hanziBuf.String())
	pinyin := strings.TrimSpace(pinyinBuf.String())
	if hanzi == "" {
		return TranslationResult{SourceText: clean, Error: "Terjemahan tidak ditemukan."}
	}

	res := TranslationResult{
		SourceText:       clean,
		DetectedLanguage: normalizeLang(detectedLang),
		Hanzi:            hanzi,
		Pinyin:           pinyin,
		Syllables:        parsePinyinSyllables(pinyin),
	}
	if res.Pinyin == "" {
		res.Pinyin = "(Pinyin tidak tersedia)"
	}

	e.cacheMu.Lock()
	if len(e.cache) >= 500 {
		e.cache = make(map[string]TranslationResult)
	}
	e.cache[cacheKey] = res
	e.cacheMu.Unlock()

	return res
}

func (e *Engine) handleTranslate(w http.ResponseWriter, r *http.Request) {
	text := r.URL.Query().Get("text")
	sl := r.URL.Query().Get("sl")
	res := e.Translate(text, sl)
	writeJSON(w, http.StatusOK, res)
}

func (e *Engine) getOrFetchTTSBytes(text string) ([]byte, string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, "", fmt.Errorf("missing text")
	}
	runes := []rune(text)
	if len(runes) > 180 {
		text = string(runes[:180])
	}

	sum := md5.Sum([]byte(text))
	filePath := filepath.Join(e.audioDir, hex.EncodeToString(sum[:])+".mp3")

	if data, err := os.ReadFile(filePath); err == nil && len(data) >= 200 {
		return data, filePath, nil
	}

	ttsURL := fmt.Sprintf(
		"https://translate.googleapis.com/translate_tts?ie=UTF-8&tl=zh-CN&client=tw-ob&q=%s",
		url.QueryEscape(text),
	)
	req, err := http.NewRequest(http.MethodGet, ttsURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/120.0.0.0 Safari/537.36")

	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("TTS unavailable: %v", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil || len(data) < 200 {
		return nil, "", fmt.Errorf("TTS audio empty")
	}
	_ = os.WriteFile(filePath, data, 0644)
	go pruneAudioCache(e.audioDir, 40)
	return data, filePath, nil
}

func (e *Engine) handleAudio(w http.ResponseWriter, r *http.Request) {
	_, filePath, err := e.getOrFetchTTSBytes(r.URL.Query().Get("text"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", "audio/mpeg")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeFile(w, r, filePath)
}

func (e *Engine) handleAudioPlay(w http.ResponseWriter, r *http.Request) {
	text := r.URL.Query().Get("text")
	speed := 1.0
	if s := r.URL.Query().Get("speed"); s != "" {
		if parsed, err := strconv.ParseFloat(s, 64); err == nil && parsed > 0.4 && parsed <= 1.5 {
			speed = parsed
		}
	}

	e.settingsMu.RLock()
	outID := e.settings.OutputDeviceID
	e.settingsMu.RUnlock()

	data, _, err := e.getOrFetchTTSBytes(text)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	if err := e.player.PlayMP3(outID, data, speed); err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

func (e *Engine) handleDevices(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		e.settingsMu.RLock()
		s := e.settings
		e.settingsMu.RUnlock()
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"inputs":         ListInputDevices(),
			"outputs":        ListOutputDevices(),
			"micDeviceId":    s.MicDeviceID,
			"outputDeviceId": s.OutputDeviceID,
		})
	case http.MethodPost:
		var req AudioSettings
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		e.settingsMu.Lock()
		e.settings = req
		saveAudioSettings(e.settingsPath, req)
		e.settingsMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "settings": req})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (e *Engine) handleTestOutput(w http.ResponseWriter, r *http.Request) {
	e.settingsMu.RLock()
	outID := e.settings.OutputDeviceID
	e.settingsMu.RUnlock()

	// Try playing Mandarin "你好" (Nǐ hǎo); fall back to built-in soft chime if offline
	if data, _, err := e.getOrFetchTTSBytes("你好"); err == nil {
		if err := e.player.PlayMP3(outID, data, 1.0); err == nil {
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "mode": "tts"})
			return
		}
	}
	chime := GenerateTestChimePCM()
	if err := e.player.PlayPCM(outID, chime, 16000, 1); err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "mode": "chime"})
}

func (e *Engine) handleTestMicStop(w http.ResponseWriter, r *http.Request) {
	wav, peak, err := e.mic.StopAndGetWAVInMemory()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	if peak < 0.015 {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":    true,
			"quiet": true,
			"msg":   "Suara terlalu pelan atau mikrofon tidak menangkap suara.",
		})
		return
	}
	e.settingsMu.RLock()
	outID := e.settings.OutputDeviceID
	e.settingsMu.RUnlock()

	if err := e.player.PlayWAV(outID, wav); err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":  true,
		"msg": "Memutar ulang suara mikrofon Anda...",
	})
}

// pruneAudioCache keeps at most maxFiles newest MP3 files so temp storage never bloats.
func pruneAudioCache(dir string, maxFiles int) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= maxFiles {
		return
	}
	type fileEntry struct {
		path    string
		modTime time.Time
	}
	var files []fileEntry
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		if info, err := ent.Info(); err == nil {
			files = append(files, fileEntry{
				path:    filepath.Join(dir, ent.Name()),
				modTime: info.ModTime(),
			})
		}
	}
	if len(files) <= maxFiles {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.After(files[j].modTime)
	})
	for _, f := range files[maxFiles:] {
		_ = os.Remove(f.path)
	}
}

func (e *Engine) loadVocabLocked() []VocabItem {
	data, err := os.ReadFile(e.vocabPath)
	if err != nil {
		return []VocabItem{}
	}
	var items []VocabItem
	if err := json.Unmarshal(data, &items); err != nil {
		return []VocabItem{}
	}
	return items
}

func (e *Engine) saveVocabLocked(items []VocabItem) error {
	data, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(e.vocabPath, data, 0644)
}

func (e *Engine) handleVocab(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		e.vocabMu.Lock()
		items := e.loadVocabLocked()
		e.vocabMu.Unlock()
		writeJSON(w, http.StatusOK, items)

	case http.MethodPost:
		var incoming VocabItem
		if err := json.NewDecoder(r.Body).Decode(&incoming); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		if strings.TrimSpace(incoming.Hanzi) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "hanzi required"})
			return
		}

		e.vocabMu.Lock()
		items := e.loadVocabLocked()
		for _, it := range items {
			if strings.EqualFold(it.Hanzi, incoming.Hanzi) && strings.EqualFold(it.SourceText, incoming.SourceText) {
				e.vocabMu.Unlock()
				writeJSON(w, http.StatusOK, map[string]interface{}{"saved": false, "duplicate": true})
				return
			}
		}
		if incoming.ID == "" {
			incoming.ID = fmt.Sprintf("%d", time.Now().UnixNano())
		}
		incoming.SavedAt = time.Now().Format("2006-01-02 15:04")
		items = append([]VocabItem{incoming}, items...)
		_ = e.saveVocabLocked(items)
		e.vocabMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]interface{}{"saved": true, "item": incoming})

	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		e.vocabMu.Lock()
		items := e.loadVocabLocked()
		filtered := make([]VocabItem, 0, len(items))
		for _, it := range items {
			if it.ID != id {
				filtered = append(filtered, it)
			}
		}
		_ = e.saveVocabLocked(filtered)
		e.vocabMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func main() {
	port := flag.Int("port", 18765, "port to listen on (0 for ephemeral)")
	flag.Parse()

	engine := NewEngine()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", withCORS(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/translate", withCORS(engine.handleTranslate))
	mux.HandleFunc("/api/audio", withCORS(engine.handleAudio))
	mux.HandleFunc("/api/audio/play", withCORS(engine.handleAudioPlay))
	mux.HandleFunc("/api/devices", withCORS(engine.handleDevices))
	mux.HandleFunc("/api/devices/test-output", withCORS(engine.handleTestOutput))
	mux.HandleFunc("/api/devices/test-mic/stop", withCORS(engine.handleTestMicStop))
	mux.HandleFunc("/api/vocab", withCORS(engine.handleVocab))
	mux.HandleFunc("/api/practice/start", withCORS(engine.handlePracticeStart))
	mux.HandleFunc("/api/practice/level", withCORS(engine.handlePracticeLevel))
	mux.HandleFunc("/api/practice/stop", withCORS(engine.handlePracticeStop))
	mux.HandleFunc("/api/practice/playback", withCORS(engine.handlePracticePlayback))
	mux.HandleFunc("/api/practice/play-self", withCORS(engine.handlePracticePlaySelf))
	mux.HandleFunc("/api/practice/clear", withCORS(engine.handlePracticeClear))

	addr := fmt.Sprintf("127.0.0.1:%d", *port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		// Fallback to any free port if default is busy
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			log.Fatalf("failed to bind: %v", err)
		}
	}

	actualPort := ln.Addr().(*net.TCPAddr).Port
	fmt.Printf("READY:%d\n", actualPort)

	if err := http.Serve(ln, mux); err != nil {
		log.Fatalf("server stopped: %v", err)
	}
}
