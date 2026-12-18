package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"
)

type CharFeedback struct {
	Char    string `json:"char"`
	Pinyin  string `json:"pinyin,omitempty"`
	Matched bool   `json:"matched"`
}

type PracticeResult struct {
	SpokenHanzi  string         `json:"spokenHanzi"`
	SpokenPinyin string         `json:"spokenPinyin"`
	TargetHanzi  string         `json:"targetHanzi"`
	TargetPinyin string         `json:"targetPinyin"`
	Score        int            `json:"score"`
	Verdict      string         `json:"verdict"` // "benar", "hampir", "coba_lagi", "kosong"
	Message      string         `json:"message"`
	Chars        []CharFeedback `json:"chars"`
	HasAudio     bool           `json:"hasAudio"`
	Error        string         `json:"error,omitempty"`
}

type sherpaOutput struct {
	Text string `json:"text"`
}

func findASRPaths() (string, string, string, error) {
	var bases []string
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		bases = append(bases, filepath.Join(dir, "asr"))
		bases = append(bases, filepath.Join(dir, "..", "..", "..", "dist", "asr"))
	}
	if cwd, err := os.Getwd(); err == nil {
		bases = append(bases, filepath.Join(cwd, "asr"))
		bases = append(bases, filepath.Join(cwd, "dist", "asr"))
		bases = append(bases, filepath.Join(cwd, "..", "dist", "asr"))
	}

	for _, base := range bases {
		exePath := filepath.Join(base, "sherpa-onnx.exe")
		modelPath := filepath.Join(base, "model", "model.int8.onnx")
		tokensPath := filepath.Join(base, "model", "tokens.txt")
		if fileExists(exePath) && fileExists(modelPath) && fileExists(tokensPath) {
			return exePath, modelPath, tokensPath, nil
		}
	}
	return "", "", "", fmt.Errorf("engine pengenalan suara (dist/asr/sherpa-onnx.exe) tidak ditemukan")
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func transcribeMandarinWAV(wavPath string) (string, error) {
	exePath, modelPath, tokensPath, err := findASRPaths()
	if err != nil {
		return "", err
	}

	cmd := exec.Command(
		exePath,
		"--tokens="+tokensPath,
		"--zipformer2-ctc-model="+modelPath,
		"--num-threads=2",
		wavPath,
	)
	cmd.Dir = filepath.Dir(exePath)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}

	var combined bytes.Buffer
	cmd.Stdout = &combined
	cmd.Stderr = &combined

	_ = cmd.Run()
	out := combined.String()

	// Find the JSON line emitted by sherpa-onnx: { "text": "..." ... }
	lines := strings.Split(out, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "{") && strings.Contains(line, "\"text\"") {
			var parsed sherpaOutput
			if err := json.Unmarshal([]byte(line), &parsed); err == nil {
				return strings.TrimSpace(parsed.Text), nil
			}
		}
	}

	return "", nil
}

func (e *Engine) EvaluatePronunciation(wavPath, targetHanzi, targetPinyin string, peak float64) PracticeResult {
	res := PracticeResult{
		TargetHanzi:  strings.TrimSpace(targetHanzi),
		TargetPinyin: strings.TrimSpace(targetPinyin),
	}

	if peak < 0.015 {
		res.Verdict = "kosong"
		res.Message = "Suara terlalu pelan atau mikrofon belum menangkap suara. Coba ucapkan lebih jelas."
		return res
	}

	spoken, err := transcribeMandarinWAV(wavPath)
	if err != nil {
		res.Error = err.Error()
		return res
	}

	res.SpokenHanzi = spoken
	if cleanCJK(spoken) == "" {
		res.Verdict = "kosong"
		res.Message = "Ucapan Mandarin belum terdeteksi. Coba dengarkan contoh lalu ulangi."
		return res
	}

	// Fetch Pinyin for spoken Hanzi so we can fairly match homophones & check tones
	spokenPinyin := ""
	tr := e.Translate(spoken, "zh-CN")
	if tr.Error == "" && tr.Pinyin != "" && !strings.HasPrefix(tr.Pinyin, "(") {
		spokenPinyin = tr.Pinyin
	}
	res.SpokenPinyin = spokenPinyin

	targetClean := cleanCJK(res.TargetHanzi)
	spokenClean := cleanCJK(spoken)

	hanziSim := runeSimilarity(targetClean, spokenClean)

	targetPyNorm := normalizePinyin(res.TargetPinyin, true)
	spokenPyNorm := normalizePinyin(spokenPinyin, true)
	pinyinToneSim := 0.0
	if targetPyNorm != "" && spokenPyNorm != "" {
		pinyinToneSim = runeSimilarity(targetPyNorm, spokenPyNorm)
	}

	targetPyFlat := normalizePinyin(res.TargetPinyin, false)
	spokenPyFlat := normalizePinyin(spokenPinyin, false)
	pinyinFlatSim := 0.0
	if targetPyFlat != "" && spokenPyFlat != "" {
		pinyinFlatSim = runeSimilarity(targetPyFlat, spokenPyFlat)
	}

	// Homophones with identical Pinyin+tone count as 100% correct pronunciation
	bestExact := hanziSim
	if pinyinToneSim > bestExact {
		bestExact = pinyinToneSim
	}

	// Blend with toneless Pinyin similarity (caps tone-only mismatch around ~76%)
	scoreFloat := bestExact
	toneIssue := false
	if pinyinFlatSim > bestExact+0.15 {
		toneIssue = true
		blended := bestExact*0.55 + pinyinFlatSim*0.45
		if blended > 0.78 {
			blended = 0.78
		}
		if blended > scoreFloat {
			scoreFloat = blended
		}
	}

	score := int(scoreFloat*100 + 0.5)
	if score > 100 {
		score = 100
	}
	if score < 0 {
		score = 0
	}
	res.Score = score

	// Per-character feedback on target Hanzi
	spokenSet := make(map[rune]int)
	for _, r := range []rune(spokenClean) {
		spokenSet[r]++
	}
	targetRunes := []rune(targetClean)
	targetSyllables := strings.Fields(res.TargetPinyin)
	res.Chars = make([]CharFeedback, 0, len(targetRunes))
	for i, trChar := range targetRunes {
		matched := false
		if score >= 95 {
			matched = true
		} else if spokenSet[trChar] > 0 {
			matched = true
			spokenSet[trChar]--
		}
		py := ""
		if len(targetSyllables) == len(targetRunes) {
			py = targetSyllables[i]
		}
		res.Chars = append(res.Chars, CharFeedback{
			Char:    string(trChar),
			Pinyin:  py,
			Matched: matched,
		})
	}

	switch {
	case score >= 85:
		res.Verdict = "benar"
		res.Message = "Tepat! Pengucapan Mandarin Anda sudah benar."
	case score >= 55:
		res.Verdict = "hampir"
		if toneIssue {
			res.Message = "Hampir tepat! Suku kata cocok, perhatikan kembali nadanya."
		} else {
			res.Message = "Hampir tepat, coba dengarkan contoh lalu ulangi sekali lagi."
		}
	default:
		res.Verdict = "coba_lagi"
		res.Message = "Belum cocok. Dengarkan suara contoh (0.7x) lalu coba ucapkan lagi."
	}

	return res
}

func cleanCJK(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func normalizePinyin(s string, keepTones bool) string {
	lower := strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range lower {
		if unicode.IsLetter(r) {
			if !keepTones {
				r = stripPinyinTone(r)
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

func stripPinyinTone(r rune) rune {
	switch r {
	case 'ā', 'á', 'ǎ', 'à':
		return 'a'
	case 'ē', 'é', 'ě', 'è':
		return 'e'
	case 'ī', 'í', 'ǐ', 'ì':
		return 'i'
	case 'ō', 'ó', 'ǒ', 'ò':
		return 'o'
	case 'ū', 'ú', 'ǔ', 'ù':
		return 'u'
	case 'ǖ', 'ǘ', 'ǚ', 'ǜ', 'ü':
		return 'v'
	default:
		return r
	}
}

func runeSimilarity(a, b string) float64 {
	ra := []rune(a)
	rb := []rune(b)
	la := len(ra)
	lb := len(rb)
	if la == 0 && lb == 0 {
		return 1.0
	}
	if la == 0 || lb == 0 {
		return 0.0
	}
	if a == b {
		return 1.0
	}

	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	dist := prev[lb]
	maxLen := la
	if lb > maxLen {
		maxLen = lb
	}
	return 1.0 - float64(dist)/float64(maxLen)
}

func (e *Engine) handlePracticeStart(w http.ResponseWriter, r *http.Request) {
	e.settingsMu.RLock()
	micID := e.settings.MicDeviceID
	e.settingsMu.RUnlock()

	if err := e.mic.Start(micID); err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":    false,
			"error": err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

func (e *Engine) handlePracticeLevel(w http.ResponseWriter, r *http.Request) {
	rec, lvl := e.mic.Level()
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"recording": rec,
		"level":     lvl,
	})
}

func (e *Engine) handlePracticeStop(w http.ResponseWriter, r *http.Request) {
	targetHanzi := r.URL.Query().Get("targetHanzi")
	targetPinyin := r.URL.Query().Get("targetPinyin")

	wavPath, _, peak, err := e.mic.StopAndSaveWAV()
	if err != nil {
		if wavPath != "" {
			_ = os.Remove(wavPath)
		}
		writeJSON(w, http.StatusOK, PracticeResult{
			TargetHanzi:  targetHanzi,
			TargetPinyin: targetPinyin,
			Verdict:      "kosong",
			Message:      err.Error(),
		})
		return
	}
	// Never keep user's voice recording on disk after evaluation
	defer os.Remove(wavPath)

	result := e.EvaluatePronunciation(wavPath, targetHanzi, targetPinyin, peak)
	result.HasAudio = len(e.mic.GetLastWAV()) > 0
	writeJSON(w, http.StatusOK, result)
}

func (e *Engine) handlePracticePlayback(w http.ResponseWriter, r *http.Request) {
	wav := e.mic.GetLastWAV()
	if len(wav) == 0 {
		http.Error(w, "tidak ada rekaman terakhir", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	http.ServeContent(w, r, "self.wav", time.Now(), bytes.NewReader(wav))
}

func (e *Engine) handlePracticeClear(w http.ResponseWriter, r *http.Request) {
	e.mic.ClearLastWAV()
	writeJSON(w, http.StatusOK, map[string]bool{"cleared": true})
}

func (e *Engine) handlePracticePlaySelf(w http.ResponseWriter, r *http.Request) {
	wav := e.mic.GetLastWAV()
	if len(wav) == 0 {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": "tidak ada rekaman terakhir"})
		return
	}
	e.settingsMu.RLock()
	outID := e.settings.OutputDeviceID
	e.settingsMu.RUnlock()

	if err := e.player.PlayWAV(outID, wav); err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}
