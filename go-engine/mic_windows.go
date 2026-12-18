package main

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	winmm                 = syscall.NewLazyDLL("winmm.dll")
	procWaveInGetNumDevs  = winmm.NewProc("waveInGetNumDevs")
	procWaveInOpen        = winmm.NewProc("waveInOpen")
	procWaveInPrepareHdr  = winmm.NewProc("waveInPrepareHeader")
	procWaveInAddBuffer   = winmm.NewProc("waveInAddBuffer")
	procWaveInStart       = winmm.NewProc("waveInStart")
	procWaveInStop        = winmm.NewProc("waveInStop")
	procWaveInReset       = winmm.NewProc("waveInReset")
	procWaveInUnprepare   = winmm.NewProc("waveInUnprepareHeader")
	procWaveInClose       = winmm.NewProc("waveInClose")
)

const (
	waveMapper     = ^uintptr(0) // WAVE_MAPPER = (UINT)-1
	waveFormatPCM  = 1
	whdrDone       = 0x00000001
	sampleRate     = 16000
	bitsPerSample  = 16
	numChannels    = 1
	chunkBytes     = 3200 // 100ms at 16kHz 16-bit mono
	numBuffers     = 4
	maxRecordBytes = sampleRate * 2 * 8 // max 8 seconds
)

type waveFormatEx struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	Size           uint16
}

type waveHdr struct {
	Data          uintptr
	BufferLength  uint32
	BytesRecorded uint32
	User          uintptr
	Flags         uint32
	Loops         uint32
	Next          uintptr
	Reserved      uintptr
}

type MicRecorder struct {
	mu           sync.Mutex
	recording    bool
	stopCh       chan struct{}
	doneCh       chan struct{}
	pcm          []byte
	lastWav      []byte // Kept only in RAM for instant self-comparison; never persisted
	currentLevel float64
	peakLevel    float64
	wavDir       string
}

func NewMicRecorder() *MicRecorder {
	dir := filepath.Join(os.TempDir(), "MandarinAssistant", "practice")
	_ = os.MkdirAll(dir, 0755)
	// Clean up any leftover voice recordings so storage never bloats
	if entries, err := os.ReadDir(dir); err == nil {
		for _, ent := range entries {
			if !ent.IsDir() && filepath.Ext(ent.Name()) == ".wav" {
				_ = os.Remove(filepath.Join(dir, ent.Name()))
			}
		}
	}
	return &MicRecorder{
		wavDir: dir,
	}
}

func (m *MicRecorder) Level() (bool, float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.recording, m.currentLevel
}

func (m *MicRecorder) Start(deviceID int) error {
	m.mu.Lock()
	if m.recording {
		m.mu.Unlock()
		return nil
	}

	numDevs, _, _ := procWaveInGetNumDevs.Call()
	if numDevs == 0 {
		m.mu.Unlock()
		return fmt.Errorf("mikrofon tidak ditemukan di Windows")
	}

	dev := waveMapper
	if deviceID >= 0 && deviceID < int(numDevs) {
		dev = uintptr(deviceID)
	}

	wfx := waveFormatEx{
		FormatTag:      waveFormatPCM,
		Channels:       numChannels,
		SamplesPerSec:  sampleRate,
		AvgBytesPerSec: sampleRate * numChannels * (bitsPerSample / 8),
		BlockAlign:     numChannels * (bitsPerSample / 8),
		BitsPerSample:  bitsPerSample,
		Size:           0,
	}

	var hWaveIn uintptr
	r, _, _ := procWaveInOpen.Call(
		uintptr(unsafe.Pointer(&hWaveIn)),
		dev,
		uintptr(unsafe.Pointer(&wfx)),
		0, 0, 0, // CALLBACK_NULL
	)
	if r != 0 {
		m.mu.Unlock()
		return fmt.Errorf("gagal membuka mikrofon (kode %d)", r)
	}

	m.recording = true
	m.pcm = make([]byte, 0, sampleRate*2*4)
	m.lastWav = nil
	m.currentLevel = 0
	m.peakLevel = 0
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	m.stopCh = stopCh
	m.doneCh = doneCh
	m.mu.Unlock()

	go m.captureLoop(hWaveIn, stopCh, doneCh)
	return nil
}

func (m *MicRecorder) captureLoop(hWaveIn uintptr, stopCh, doneCh chan struct{}) {
	defer close(doneCh)

	bufs := make([][]byte, numBuffers)
	hdrs := make([]waveHdr, numBuffers)

	for i := 0; i < numBuffers; i++ {
		bufs[i] = make([]byte, chunkBytes)
		hdrs[i] = waveHdr{
			Data:         uintptr(unsafe.Pointer(&bufs[i][0])),
			BufferLength: chunkBytes,
		}
		procWaveInPrepareHdr.Call(hWaveIn, uintptr(unsafe.Pointer(&hdrs[i])), unsafe.Sizeof(hdrs[i]))
		procWaveInAddBuffer.Call(hWaveIn, uintptr(unsafe.Pointer(&hdrs[i])), unsafe.Sizeof(hdrs[i]))
	}

	procWaveInStart.Call(hWaveIn)

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	stopped := false
	for !stopped {
		select {
		case <-stopCh:
			stopped = true
		case <-ticker.C:
			for i := 0; i < numBuffers; i++ {
				if (hdrs[i].Flags & whdrDone) != 0 {
					n := int(hdrs[i].BytesRecorded)
					if n > 0 {
						chunk := bufs[i][:n]
						lvl := computeRMS(chunk)
						m.mu.Lock()
						m.currentLevel = lvl
						if lvl > m.peakLevel {
							m.peakLevel = lvl
						}
						if len(m.pcm)+n <= maxRecordBytes {
							m.pcm = append(m.pcm, chunk...)
						} else {
							stopped = true
						}
						m.mu.Unlock()
					}
					if !stopped {
						hdrs[i].BytesRecorded = 0
						hdrs[i].Flags &^= whdrDone
						procWaveInAddBuffer.Call(hWaveIn, uintptr(unsafe.Pointer(&hdrs[i])), unsafe.Sizeof(hdrs[i]))
					}
				}
			}
		}
	}

	procWaveInStop.Call(hWaveIn)
	procWaveInReset.Call(hWaveIn)

	// Drain any remaining recorded bytes before unpreparing
	for i := 0; i < numBuffers; i++ {
		if (hdrs[i].Flags&whdrDone) != 0 && hdrs[i].BytesRecorded > 0 {
			n := int(hdrs[i].BytesRecorded)
			m.mu.Lock()
			if len(m.pcm)+n <= maxRecordBytes {
				m.pcm = append(m.pcm, bufs[i][:n]...)
			}
			m.mu.Unlock()
		}
		procWaveInUnprepare.Call(hWaveIn, uintptr(unsafe.Pointer(&hdrs[i])), unsafe.Sizeof(hdrs[i]))
	}
	procWaveInClose.Call(hWaveIn)

	m.mu.Lock()
	m.recording = false
	m.currentLevel = 0
	m.mu.Unlock()
}

func (m *MicRecorder) StopAndSaveWAV() (string, float64, float64, error) {
	m.mu.Lock()
	if !m.recording && len(m.pcm) == 0 {
		m.mu.Unlock()
		return "", 0, 0, fmt.Errorf("tidak ada rekaman aktif")
	}
	stopCh := m.stopCh
	doneCh := m.doneCh
	if m.recording && stopCh != nil {
		select {
		case <-stopCh:
		default:
			close(stopCh)
		}
	}
	m.mu.Unlock()

	if doneCh != nil {
		<-doneCh
	}

	m.mu.Lock()
	pcmCopy := make([]byte, len(m.pcm))
	copy(pcmCopy, m.pcm)
	peak := m.peakLevel
	m.mu.Unlock()

	if len(pcmCopy) < 3200 {
		return "", 0, peak, fmt.Errorf("rekaman terlalu singkat, ucapkan sedikit lebih lama")
	}

	durationSec := float64(len(pcmCopy)) / float64(sampleRate*2)
	wavBytes := buildWAVBytes(pcmCopy)

	m.mu.Lock()
	m.lastWav = wavBytes
	m.pcm = nil
	m.mu.Unlock()

	wavPath := filepath.Join(m.wavDir, "last_practice.wav")
	if err := os.WriteFile(wavPath, wavBytes, 0600); err != nil {
		return "", durationSec, peak, err
	}
	return wavPath, durationSec, peak, nil
}

// StopAndGetWAVInMemory stops recording and returns WAV bytes purely in RAM (0 disk writes).
func (m *MicRecorder) StopAndGetWAVInMemory() ([]byte, float64, error) {
	m.mu.Lock()
	if !m.recording && len(m.pcm) == 0 {
		m.mu.Unlock()
		return nil, 0, fmt.Errorf("tidak ada rekaman aktif")
	}
	stopCh := m.stopCh
	doneCh := m.doneCh
	if m.recording && stopCh != nil {
		select {
		case <-stopCh:
		default:
			close(stopCh)
		}
	}
	m.mu.Unlock()

	if doneCh != nil {
		<-doneCh
	}

	m.mu.Lock()
	pcmCopy := make([]byte, len(m.pcm))
	copy(pcmCopy, m.pcm)
	peak := m.peakLevel
	m.pcm = nil
	m.mu.Unlock()

	if len(pcmCopy) < 1600 {
		return nil, peak, fmt.Errorf("rekaman terlalu singkat")
	}
	return buildWAVBytes(pcmCopy), peak, nil
}

func (m *MicRecorder) GetLastWAV() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.lastWav) == 0 {
		return nil
	}
	out := make([]byte, len(m.lastWav))
	copy(out, m.lastWav)
	return out
}

func (m *MicRecorder) ClearLastWAV() {
	m.mu.Lock()
	m.lastWav = nil
	m.mu.Unlock()
}

func computeRMS(pcm []byte) float64 {
	samples := len(pcm) / 2
	if samples == 0 {
		return 0
	}
	var sum float64
	for i := 0; i < samples; i++ {
		s := int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2]))
		f := float64(s) / 32768.0
		sum += f * f
	}
	rms := math.Sqrt(sum / float64(samples))
	// Scale so normal speech sits nicely in 0.15 - 1.0
	scaled := rms * 4.5
	if scaled > 1.0 {
		scaled = 1.0
	}
	return scaled
}

func buildWAVBytes(pcm []byte) []byte {
	dataSize := uint32(len(pcm))
	fileSize := 36 + dataSize

	buf := make([]byte, 44+len(pcm))
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], fileSize)
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], waveFormatPCM)
	binary.LittleEndian.PutUint16(buf[22:24], numChannels)
	binary.LittleEndian.PutUint32(buf[24:28], sampleRate)
	binary.LittleEndian.PutUint32(buf[28:32], sampleRate*numChannels*(bitsPerSample/8))
	binary.LittleEndian.PutUint16(buf[32:34], numChannels*(bitsPerSample/8))
	binary.LittleEndian.PutUint16(buf[34:36], bitsPerSample)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], dataSize)
	copy(buf[44:], pcm)
	return buf
}
