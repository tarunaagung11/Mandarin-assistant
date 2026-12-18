# Asisten Belajar Mandarin (中文助手)

Aplikasi overlay desktop Windows untuk belajar bahasa Mandarin secara real-time di atas aplikasi apa saja (Browser, Word, PDF, Chat, dll.), dibangun dengan **Rust** + **Go**.

## Fitur Utama
- **Terjemahan Instan (Indonesia & Inggris → Mandarin):** Arahkan kursor ke kata di layar, blok teks otomatis, atau salin (`Ctrl+C`) lalu tekan `Alt+Q`.
- **Pinyin Berwarna 4 Nada:** Membedakan nada 1 (datar), 2 (naik), 3 (turun-naik), dan 4 (turun).
- **Pengucapan Mandarin:** Putar kecepatan normal (`1.0x`) dan pelan (`0.7x`) dengan cache audio lokal.
- **Latih Pengucapan via Mikrofon (Offline ASR):** Ucapkan kata Mandarin ke mikrofon untuk mendapatkan skor ketepatan & sorotan per karakter Hanzi menggunakan `sherpa-onnx` lokal.
- **Smart Auto-Dismiss & Pin:** Popup otomatis tertutup saat kursor digeser menjauh, dan tetap terbuka saat di-pin.
- **Anti-Cheat Safe:** Tanpa `keybd_event`/`SendInput`, tanpa hook game, dan otomatis jeda saat game fullscreen aktif.
- **Shortcut Global:**
  - `Alt + Shift + M` — Aktifkan / Nonaktifkan asisten
  - `Alt + Q` — Terjemahkan teks yang diblok atau baru disalin

## Arsitektur
- `rust-app/` — Aplikasi desktop Windows (`tao` + `wry` WebView2, Windows UI Automation, `tray-icon`, `global-hotkey`).
- `go-engine/` — Engine lokal HTTP/JSON (Go stdlib): terjemahan & parser nada Pinyin, cache TTS audio, perekam mikrofon (`winmm.dll`), evaluasi pengucapan (`sherpa-onnx`), dan penyimpanan kosakata (`vocab.json`).

## Build & Menjalankan
1. Unduh runtime & model pengenalan suara Mandarin offline (sekali saja):
   ```powershell
   .\setup-asr.ps1
   ```
2. Compile Go engine & Rust desktop app:
   ```powershell
   .\build.ps1
   ```
3. Jalankan aplikasi:
   ```powershell
   .\Jalankan-MandarinAssistant.bat
   ```
