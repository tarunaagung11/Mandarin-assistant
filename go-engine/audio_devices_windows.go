package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"

	mp3 "github.com/hajimehoshi/go-mp3"
)

var (
	procWaveInGetDevCapsW  = winmm.NewProc("waveInGetDevCapsW")
	procWaveOutGetNumDevs  = winmm.NewProc("waveOutGetNumDevs")
	procWaveOutGetDevCapsW = winmm.NewProc("waveOutGetDevCapsW")
	procWaveOutOpen        = winmm.NewProc("waveOutOpen")
	procWaveOutPrepareHdr  = winmm.NewProc("waveOutPrepareHeader")
	procWaveOutWrite       = winmm.NewProc("waveOutWrite")
	procWaveOutReset       = winmm.NewProc("waveOutReset")
	procWaveOutUnprepare   = winmm.NewProc("waveOutUnprepareHeader")
	procWaveOutClose       = winmm.NewProc("waveOutClose")
)

type AudioDevice struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type AudioSettings struct {
	MicDeviceID    int `json:"micDeviceId"`
	OutputDeviceID int `json:"outputDeviceId"`
}

// WAVEINCAPSW (Windows x64/x86 layout: 80 bytes)
type waveInCapsW struct {
	Mid           uint16
	Pid           uint16
	DriverVersion uint32
	Pname         [32]uint16
	Formats       uint32
	Channels      uint16
	Reserved1     uint16
}

// WAVEOUTCAPSW (Windows x64/x86 layout: 84 bytes)
type waveOutCapsW struct {
	Mid           uint16
	Pid           uint16
	DriverVersion uint32
	Pname         [32]uint16
	Formats       uint32
	Channels      uint16
	Reserved1     uint16
	Support       uint32
}

func ListInputDevices() []AudioDevice {
	devices := []AudioDevice{{ID: -1, Name: "Default Windows"}}
	n, _, _ := procWaveInGetNumDevs.Call()
	for i := 0; i < int(n); i++ {
		var caps waveInCapsW
		r, _, _ := procWaveInGetDevCapsW.Call(uintptr(i), uintptr(unsafe.Pointer(&caps)), unsafe.Sizeof(caps))
		if r == 0 {
			name := syscall.UTF16ToString(caps.Pname[:])
			if name == "" {
				name = fmt.Sprintf("Mikrofon #%d", i+1)
			}
			devices = append(devices, AudioDevice{ID: i, Name: name})
		}
	}
	return devices
}

func ListOutputDevices() []AudioDevice {
	devices := []AudioDevice{{ID: -1, Name: "Default Windows"}}
	n, _, _ := procWaveOutGetNumDevs.Call()
	for i := 0; i < int(n); i++ {
		var caps waveOutCapsW
		r, _, _ := procWaveOutGetDevCapsW.Call(uintptr(i), uintptr(unsafe.Pointer(&caps)), unsafe.Sizeof(caps))
		if r == 0 {
			name := syscall.UTF16ToString(caps.Pname[:])
			if name == "" {
				name = fmt.Sprintf("Speaker #%d", i+1)
			}
			devices = append(devices, AudioDevice{ID: i, Name: name})
		}
	}
	return devices
}

func loadAudioSettings(path string) AudioSettings {
	def := AudioSettings{MicDeviceID: -1, OutputDeviceID: -1}
	data, err := os.ReadFile(path)
	if err != nil {
		return def
	}
	var s AudioSettings
	if err := json.Unmarshal(data, &s); err != nil {
		return def
	}
	return s
}

func saveAudioSettings(path string, s AudioSettings) {
	if data, err := json.MarshalIndent(s, "", "  "); err == nil {
		_ = os.WriteFile(path, data, 0644)
	}
}

type AudioPlayer struct {
	mu     sync.Mutex
	stopCh chan struct{}
	doneCh chan struct{}
}

func NewAudioPlayer() *AudioPlayer {
	return &AudioPlayer{}
}

func (p *AudioPlayer) Stop() {
	p.mu.Lock()
	stopCh := p.stopCh
	doneCh := p.doneCh
	if stopCh != nil {
		select {
		case <-stopCh:
		default:
			close(stopCh)
		}
		p.stopCh = nil
	}
	p.mu.Unlock()

	if doneCh != nil {
		<-doneCh
	}
}

func (p *AudioPlayer) PlayMP3(deviceID int, mp3Bytes []byte, speed float64) error {
	dec, err := mp3.NewDecoder(bytes.NewReader(mp3Bytes))
	if err != nil {
		return err
	}
	pcm, err := io.ReadAll(dec)
	if err != nil || len(pcm) == 0 {
		return fmt.Errorf("gagal mendekode audio MP3")
	}

	rate := uint32(dec.SampleRate())
	if speed > 0.4 && speed < 1.5 && speed != 1.0 {
		rate = uint32(float64(rate) * speed)
		if rate < 8000 {
			rate = 8000
		}
	}
	return p.PlayPCM(deviceID, pcm, rate, 2)
}

func (p *AudioPlayer) PlayWAV(deviceID int, wavBytes []byte) error {
	if len(wavBytes) <= 44 {
		return fmt.Errorf("data WAV terlalu pendek")
	}
	channels := binary.LittleEndian.Uint16(wavBytes[22:24])
	rate := binary.LittleEndian.Uint32(wavBytes[24:28])
	if channels == 0 {
		channels = 1
	}
	if rate == 0 {
		rate = 16000
	}
	return p.PlayPCM(deviceID, wavBytes[44:], rate, channels)
}

func (p *AudioPlayer) PlayPCM(deviceID int, pcm []byte, rate uint32, channels uint16) error {
	p.Stop()

	dev := waveMapper
	if deviceID >= 0 {
		dev = uintptr(deviceID)
	}

	wfx := waveFormatEx{
		FormatTag:      waveFormatPCM,
		Channels:       channels,
		SamplesPerSec:  rate,
		AvgBytesPerSec: rate * uint32(channels) * 2,
		BlockAlign:     channels * 2,
		BitsPerSample:  16,
		Size:           0,
	}

	var hWaveOut uintptr
	r, _, _ := procWaveOutOpen.Call(
		uintptr(unsafe.Pointer(&hWaveOut)),
		dev,
		uintptr(unsafe.Pointer(&wfx)),
		0, 0, 0, // CALLBACK_NULL
	)
	if r != 0 {
		return fmt.Errorf("gagal membuka perangkat audio output (kode %d)", r)
	}

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})

	p.mu.Lock()
	p.stopCh = stopCh
	p.doneCh = doneCh
	p.mu.Unlock()

	pcmCopy := make([]byte, len(pcm))
	copy(pcmCopy, pcm)

	go func() {
		defer close(doneCh)

		hdr := waveHdr{
			Data:         uintptr(unsafe.Pointer(&pcmCopy[0])),
			BufferLength: uint32(len(pcmCopy)),
		}
		procWaveOutPrepareHdr.Call(hWaveOut, uintptr(unsafe.Pointer(&hdr)), unsafe.Sizeof(hdr))
		procWaveOutWrite.Call(hWaveOut, uintptr(unsafe.Pointer(&hdr)), unsafe.Sizeof(hdr))

		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()

		for {
			if (hdr.Flags & whdrDone) != 0 {
				break
			}
			select {
			case <-stopCh:
				procWaveOutReset.Call(hWaveOut)
				goto cleanup
			case <-ticker.C:
			}
		}

	cleanup:
		procWaveOutUnprepare.Call(hWaveOut, uintptr(unsafe.Pointer(&hdr)), unsafe.Sizeof(hdr))
		procWaveOutClose.Call(hWaveOut)
	}()

	return nil
}

// GenerateTestChimePCM synthesizes a gentle two-tone chime (16kHz 16-bit mono PCM) for offline speaker testing.
func GenerateTestChimePCM() []byte {
	const sr = 16000
	notes := []struct {
		freq float64
		ms   int
	}{
		{523.25, 160}, // C5
		{659.25, 240}, // E5
	}
	var totalSamples int
	for _, n := range notes {
		totalSamples += (sr * n.ms) / 1000
	}
	buf := make([]byte, totalSamples*2)
	offset := 0
	for _, n := range notes {
		count := (sr * n.ms) / 1000
		for i := 0; i < count; i++ {
			t := float64(i) / float64(sr)
			env := 1.0
			if i < 200 {
				env = float64(i) / 200.0
			} else if i > count-400 {
				env = float64(count-i) / 400.0
			}
			sample := int16(math.Sin(2*math.Pi*n.freq*t) * 9000 * env)
			binary.LittleEndian.PutUint16(buf[(offset+i)*2:(offset+i)*2+2], uint16(sample))
		}
		offset += count
	}
	return buf
}
