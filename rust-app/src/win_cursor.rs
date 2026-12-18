use std::ffi::c_void;
use std::sync::{
    atomic::{AtomicBool, AtomicU8, Ordering},
    Arc, Mutex,
};
use std::thread;
use std::time::{Duration, Instant};

use windows::core::w;
use windows::Win32::Foundation::{
    GetLastError, ERROR_ALREADY_EXISTS, HANDLE, HGLOBAL, HWND, POINT, RECT,
};
use windows::Win32::Graphics::Dwm::{
    DwmExtendFrameIntoClientArea, DwmSetWindowAttribute, DWMWCP_ROUND, DWMWA_BORDER_COLOR,
    DWMWA_CAPTION_COLOR, DWMWA_USE_IMMERSIVE_DARK_MODE, DWMWA_WINDOW_CORNER_PREFERENCE,
};
use windows::Win32::UI::Controls::MARGINS;
use windows::Win32::System::Com::{
    CoCreateInstance, CoInitializeEx, CoUninitialize, CLSCTX_INPROC_SERVER, COINIT_APARTMENTTHREADED,
};
use windows::Win32::System::DataExchange::{CloseClipboard, GetClipboardData, OpenClipboard};
use windows::Win32::System::Memory::{GlobalLock, GlobalUnlock};
use windows::Win32::System::Threading::{CreateMutexW, GetCurrentProcessId};
use windows::Win32::UI::Accessibility::{
    CUIAutomation, IUIAutomation, IUIAutomationTextPattern, IUIAutomationValuePattern,
    TextUnit_Word, UIA_ButtonControlTypeId, UIA_DataItemControlTypeId, UIA_HyperlinkControlTypeId,
    UIA_ListItemControlTypeId, UIA_MenuItemControlTypeId, UIA_TabItemControlTypeId,
    UIA_TextControlTypeId, UIA_TextPatternId, UIA_TreeItemControlTypeId, UIA_ValuePatternId,
};
use windows::Win32::UI::Input::KeyboardAndMouse::{GetAsyncKeyState, VK_MENU};
use windows::Win32::UI::Shell::{
    SHQueryUserNotificationState, QUNS_BUSY, QUNS_RUNNING_D3D_FULL_SCREEN,
};
use windows::Win32::UI::WindowsAndMessaging::{
    FindWindowW, GetCursorPos, GetSystemMetrics, GetWindowLongW, GetWindowRect,
    GetWindowThreadProcessId, SetForegroundWindow, SetWindowLongW, SetWindowPos, ShowWindow,
    WindowFromPoint, GWL_EXSTYLE, GWL_STYLE, SM_CXSCREEN, SM_CYSCREEN, SWP_FRAMECHANGED,
    SWP_NOACTIVATE, SWP_NOMOVE, SWP_NOSIZE, SWP_NOZORDER, SW_RESTORE, SW_SHOW, WS_BORDER,
    WS_CAPTION, WS_DLGFRAME, WS_EX_NOACTIVATE, WS_EX_TOOLWINDOW, WS_MAXIMIZEBOX, WS_MINIMIZEBOX,
    WS_POPUP, WS_SYSMENU, WS_THICKFRAME,
};

const CF_UNICODETEXT: u32 = 13;

pub const MODE_AUTO: u8 = 0;
pub const MODE_ALT: u8 = 1;
pub const MODE_OFF: u8 = 2;

#[derive(Debug, Clone)]
pub struct CapturedText {
    pub text: String,
    pub x: i32,
    pub y: i32,
}

pub struct PopupTrackState {
    pub visible: bool,
    pub pinned: bool,
    pub origin_x: i32,
    pub origin_y: i32,
    pub shown_at: Instant,
    pub entered_popup: bool,
    pub left_since: Option<Instant>,
}

impl Default for PopupTrackState {
    fn default() -> Self {
        Self {
            visible: false,
            pinned: false,
            origin_x: 0,
            origin_y: 0,
            shown_at: Instant::now(),
            entered_popup: false,
            left_since: None,
        }
    }
}

pub fn get_window_rect(hwnd_raw: isize) -> Option<(i32, i32, i32, i32)> {
    unsafe {
        let hwnd = HWND(hwnd_raw as *mut c_void);
        let mut rect = RECT::default();
        if GetWindowRect(hwnd, &mut rect).is_ok() {
            Some((rect.left, rect.top, rect.right, rect.bottom))
        } else {
            None
        }
    }
}

/// Resizes a WS_POPUP overlay HWND directly in physical pixels without activating or moving it.
pub fn resize_overlay_hwnd(hwnd_raw: isize, width_px: i32, height_px: i32) {
    unsafe {
        let hwnd = HWND(hwnd_raw as *mut c_void);
        let _ = SetWindowPos(
            hwnd,
            None,
            0,
            0,
            width_px,
            height_px,
            SWP_NOMOVE | SWP_NOZORDER | SWP_NOACTIVATE,
        );
    }
}

/// Ensures only one instance runs at a time; if already running, brings its dashboard to front.
pub fn acquire_single_instance() -> Option<HANDLE> {
    unsafe {
        let handle = CreateMutexW(None, true, w!("MandarinAssistant_Rust_SingleInstance")).ok()?;
        if GetLastError() == ERROR_ALREADY_EXISTS {
            if let Ok(existing) = FindWindowW(None, w!("Asisten Mandarin")) {
                if !existing.0.is_null() {
                    let _ = ShowWindow(existing, SW_SHOW);
                    let _ = ShowWindow(existing, SW_RESTORE);
                    let _ = SetForegroundWindow(existing);
                }
            }
            return None;
        }
        Some(handle)
    }
}

/// Removes Windows 10/11 DWM white borders, resize frame, and Alt+Tab entry from the floating popup.
/// dark hairline DWM border (#262A36), and native drop shadow (zero white border/titlebar).
pub fn apply_borderless_overlay_style(hwnd_raw: isize) {
    unsafe {
        let hwnd = HWND(hwnd_raw as *mut c_void);

        // Strip all caption/frame/menu bits and switch to pure WS_POPUP
        let style = GetWindowLongW(hwnd, GWL_STYLE) as u32;
        let strip = WS_CAPTION.0
            | WS_THICKFRAME.0
            | WS_BORDER.0
            | WS_DLGFRAME.0
            | WS_SYSMENU.0
            | WS_MINIMIZEBOX.0
            | WS_MAXIMIZEBOX.0;
        let clean_style = (style & !strip) | WS_POPUP.0;
        SetWindowLongW(hwnd, GWL_STYLE, clean_style as i32);

        // Non-activating tool window (hidden from Alt+Tab and taskbar)
        let ex_style = GetWindowLongW(hwnd, GWL_EXSTYLE) as u32;
        let new_ex = ex_style | WS_EX_TOOLWINDOW.0 | WS_EX_NOACTIVATE.0;
        SetWindowLongW(hwnd, GWL_EXSTYLE, new_ex as i32);

        // Enable subtle native DWM drop shadow on WS_POPUP
        let margins = MARGINS {
            cxLeftWidth: 0,
            cxRightWidth: 0,
            cyTopHeight: 0,
            cyBottomHeight: 1,
        };
        let _ = DwmExtendFrameIntoClientArea(hwnd, &margins);

        // Native Windows 11 rounded corners + subtle dark hairline border (COLORREF 0x00BBGGRR)
        let round = DWMWCP_ROUND.0 as u32;
        let _ = DwmSetWindowAttribute(
            hwnd,
            DWMWA_WINDOW_CORNER_PREFERENCE,
            &round as *const u32 as *const c_void,
            std::mem::size_of::<u32>() as u32,
        );
        let dark_border: u32 = 0x00362A26; // #262A36
        let _ = DwmSetWindowAttribute(
            hwnd,
            DWMWA_BORDER_COLOR,
            &dark_border as *const u32 as *const c_void,
            std::mem::size_of::<u32>() as u32,
        );

        let _ = SetWindowPos(
            hwnd,
            None,
            0,
            0,
            0,
            0,
            SWP_NOMOVE | SWP_NOSIZE | SWP_NOZORDER | SWP_NOACTIVATE | SWP_FRAMECHANGED,
        );
    }
}

/// Applies native Windows 10/11 dark titlebar matching #111318 to the dashboard window.
pub fn apply_dark_titlebar(hwnd_raw: isize) {
    unsafe {
        let hwnd = HWND(hwnd_raw as *mut c_void);
        let dark: u32 = 1;
        let _ = DwmSetWindowAttribute(
            hwnd,
            DWMWA_USE_IMMERSIVE_DARK_MODE,
            &dark as *const u32 as *const c_void,
            std::mem::size_of::<u32>() as u32,
        );
        // COLORREF is 0x00BBGGRR -> #111318 = 0x00181311
        let caption_color: u32 = 0x00181311;
        let _ = DwmSetWindowAttribute(
            hwnd,
            DWMWA_CAPTION_COLOR,
            &caption_color as *const u32 as *const c_void,
            std::mem::size_of::<u32>() as u32,
        );
    }
}

/// Anti-cheat safe detection: uses read-only Windows Shell API (no OpenProcess, no hooks).
/// Returns true when a fullscreen Direct3D/Vulkan/OpenGL game or presentation is active.
pub fn is_fullscreen_game_active() -> bool {
    unsafe {
        match SHQueryUserNotificationState() {
            Ok(state) => state == QUNS_RUNNING_D3D_FULL_SCREEN || state == QUNS_BUSY,
            Err(_) => false,
        }
    }
}

pub fn get_cursor_pos() -> (i32, i32) {
    unsafe {
        let mut pt = POINT::default();
        if GetCursorPos(&mut pt).is_ok() {
            (pt.x, pt.y)
        } else {
            (200, 200)
        }
    }
}

pub fn get_screen_size() -> (i32, i32) {
    unsafe {
        let w = GetSystemMetrics(SM_CXSCREEN);
        let h = GetSystemMetrics(SM_CYSCREEN);
        (if w > 0 { w } else { 1920 }, if h > 0 { h } else { 1080 })
    }
}

pub fn spawn_hover_watcher<F, G, H>(
    enabled: Arc<AtomicBool>,
    mode: Arc<AtomicU8>,
    auto_select: Arc<AtomicBool>,
    popup_hwnd: isize,
    popup_state: Arc<Mutex<PopupTrackState>>,
    on_capture: F,
    on_game_pause: G,
    on_auto_hide: H,
) where
    F: Fn(CapturedText) + Send + 'static,
    G: Fn(bool) + Send + 'static,
    H: Fn() + Send + 'static,
{
    thread::spawn(move || {
        unsafe {
            let _ = CoInitializeEx(None, COINIT_APARTMENTTHREADED);
        }

        let uia: Option<IUIAutomation> = unsafe {
            CoCreateInstance(&CUIAutomation, None, CLSCTX_INPROC_SERVER).ok()
        };
        let own_pid = unsafe { GetCurrentProcessId() };

        let mut last_pos = get_cursor_pos();
        let mut still_since = Instant::now();
        let mut triggered = false;
        let mut last_word = String::new();
        let mut last_word_time = Instant::now() - Duration::from_secs(10);
        let mut was_game_paused = false;
        let mut last_sel_poll = Instant::now() - Duration::from_secs(1);

        // Read-only selection tracking (anti-cheat safe: zero keybd_event / SendInput)
        let mut pending_sel = String::new();
        let mut pending_sel_since = Instant::now();
        let mut last_emitted_sel = String::new();

        loop {
            let current_mode = mode.load(Ordering::Relaxed);
            let alt_down = if current_mode == MODE_ALT {
                unsafe { (GetAsyncKeyState(VK_MENU.0 as i32) as u16) & 0x8000 != 0 }
            } else {
                false
            };

            let sleep_ms = if alt_down { 55 } else { 95 };
            thread::sleep(Duration::from_millis(sleep_ms));

            let cur = get_cursor_pos();
            let moved_dist = (cur.0 - last_pos.0).abs().max((cur.1 - last_pos.1).abs());

            // Smart Cursor-Distance Auto-Dismiss (pause auto-hide while actively holding Alt to scan words)
            let popup_is_visible = {
                if let Ok(st) = popup_state.lock() {
                    st.visible
                } else {
                    false
                }
            };

            let should_auto_hide = if alt_down {
                false
            } else if let Ok(mut st) = popup_state.lock() {
                if st.visible && !st.pinned {
                    if let Some((left, top, right, bottom)) = get_window_rect(popup_hwnd) {
                        let inside_popup = cur.0 >= left - 18
                            && cur.0 <= right + 18
                            && cur.1 >= top - 18
                            && cur.1 <= bottom + 18;

                        if inside_popup {
                            st.entered_popup = true;
                            st.left_since = None;
                            false
                        } else if st.entered_popup {
                            let far_from_popup = cur.0 < left - 42
                                || cur.0 > right + 42
                                || cur.1 < top - 42
                                || cur.1 > bottom + 42;
                            if far_from_popup {
                                let since = *st.left_since.get_or_insert_with(Instant::now);
                                if since.elapsed() >= Duration::from_millis(220) {
                                    st.visible = false;
                                    st.left_since = None;
                                    true
                                } else {
                                    false
                                }
                            } else {
                                st.left_since = None;
                                false
                            }
                        } else if st.shown_at.elapsed() >= Duration::from_millis(380) {
                            let safe_left = st.origin_x.min(left) - 55;
                            let safe_right = st.origin_x.max(right) + 55;
                            let safe_top = st.origin_y.min(top) - 55;
                            let safe_bottom = st.origin_y.max(bottom) + 55;

                            let outside_safe = cur.0 < safe_left
                                || cur.0 > safe_right
                                || cur.1 < safe_top
                                || cur.1 > safe_bottom;

                            if outside_safe {
                                let since = *st.left_since.get_or_insert_with(Instant::now);
                                if since.elapsed() >= Duration::from_millis(200) {
                                    st.visible = false;
                                    st.left_since = None;
                                    true
                                } else {
                                    false
                                }
                            } else {
                                st.left_since = None;
                                false
                            }
                        } else {
                            false
                        }
                    } else {
                        false
                    }
                } else {
                    false
                }
            } else {
                false
            };

            if should_auto_hide {
                on_auto_hide();
            }

            if !enabled.load(Ordering::Relaxed) {
                last_pos = cur;
                triggered = false;
                pending_sel.clear();
                last_emitted_sel.clear();
                thread::sleep(Duration::from_millis(160));
                continue;
            }

            // Anti-Cheat Safe Pause: never query UIA or show overlay while a fullscreen game is active
            let game_active = is_fullscreen_game_active();
            if game_active != was_game_paused {
                was_game_paused = game_active;
                on_game_pause(game_active);
            }
            if game_active {
                last_pos = cur;
                triggered = false;
                pending_sel.clear();
                thread::sleep(Duration::from_millis(400));
                continue;
            }

            // 1. Auto-translate highlighted/blocked text (throttled & skipped while holding Alt or moving fast)
            if !alt_down
                && moved_dist <= 6
                && auto_select.load(Ordering::Relaxed)
                && last_sel_poll.elapsed() >= Duration::from_millis(300)
            {
                last_sel_poll = Instant::now();
                if let Some(ref automation) = uia {
                    match read_uia_selection_with(automation, own_pid) {
                        Some(sel) if is_translatable_candidate(&sel) => {
                            if sel != pending_sel {
                                pending_sel = sel;
                                pending_sel_since = Instant::now();
                            } else if pending_sel != last_emitted_sel
                                && pending_sel_since.elapsed() >= Duration::from_millis(280)
                            {
                                last_emitted_sel = pending_sel.clone();
                                last_word = pending_sel.clone();
                                last_word_time = Instant::now();
                                triggered = true;
                                on_capture(CapturedText {
                                    text: pending_sel.clone(),
                                    x: cur.0,
                                    y: cur.1,
                                });
                                continue;
                            }
                        }
                        _ => {
                            pending_sel.clear();
                            last_emitted_sel.clear();
                        }
                    }
                }
            }

            if current_mode == MODE_OFF {
                last_pos = cur;
                triggered = false;
                continue;
            }

            if current_mode == MODE_ALT && !alt_down {
                last_pos = cur;
                still_since = Instant::now();
                triggered = false;
                continue;
            }

            let move_thresh = if current_mode == MODE_ALT { 10 } else { 5 };
            if moved_dist > move_thresh {
                last_pos = cur;
                still_since = Instant::now();
                triggered = false;
                continue;
            }

            if triggered {
                continue;
            }

            let delay_ms = if current_mode == MODE_ALT { 75 } else { 450 };
            if still_since.elapsed() < Duration::from_millis(delay_ms) {
                continue;
            }

            // Ignore our own windows
            unsafe {
                let hwnd = WindowFromPoint(POINT { x: cur.0, y: cur.1 });
                if !hwnd.0.is_null() {
                    let mut pid: u32 = 0;
                    GetWindowThreadProcessId(hwnd, Some(&mut pid));
                    if pid == own_pid {
                        triggered = true;
                        continue;
                    }
                }
            }

            triggered = true;

            if let Some(ref automation) = uia {
                if let Some(word) = extract_text_at_point(automation, cur.0, cur.1, own_pid) {
                    if is_translatable_candidate(&word) {
                        // Only suppress duplicate if popup is STILL visible showing that exact word
                        let same_visible = popup_is_visible
                            && word.eq_ignore_ascii_case(&last_word)
                            && last_word_time.elapsed() < Duration::from_secs(3);
                        if !same_visible {
                            last_word = word.clone();
                            last_word_time = Instant::now();
                            on_capture(CapturedText {
                                text: word,
                                x: cur.0,
                                y: cur.1,
                            });
                        }
                    }
                }
            }
        }

        #[allow(unreachable_code)]
        unsafe {
            CoUninitialize();
        }
    });
}

fn extract_text_at_point(
    uia: &IUIAutomation,
    x: i32,
    y: i32,
    own_pid: u32,
) -> Option<String> {
    unsafe {
        let pt = POINT { x, y };
        let el = uia.ElementFromPoint(pt).ok()?;
        if let Ok(pid) = el.CurrentProcessId() {
            if pid as u32 == own_pid {
                return None;
            }
        }

        // 1. Try TextPattern.RangeFromPoint (Word, Notepad, Browsers, VS Code, etc.)
        // If cursor lands on whitespace between words, nudge ±6px horizontally to catch adjacent word.
        if let Ok(text_pat) = el.GetCurrentPatternAs::<IUIAutomationTextPattern>(UIA_TextPatternId) {
            for dx in [0, -6, 6] {
                let probe = POINT { x: x + dx, y };
                if let Ok(range) = text_pat.RangeFromPoint(probe) {
                    if range.ExpandToEnclosingUnit(TextUnit_Word).is_ok() {
                        if let Ok(bstr) = range.GetText(80) {
                            let cleaned = clean_word(&bstr.to_string());
                            if !cleaned.is_empty() {
                                return Some(cleaned);
                            }
                        }
                    }
                }
            }
        }

        // 2. Fallback to Element.Name for short UI controls (links, labels, chat items, buttons)
        if let Ok(ct) = el.CurrentControlType() {
            let allowed = ct == UIA_TextControlTypeId
                || ct == UIA_HyperlinkControlTypeId
                || ct == UIA_ButtonControlTypeId
                || ct == UIA_ListItemControlTypeId
                || ct == UIA_MenuItemControlTypeId
                || ct == UIA_TabItemControlTypeId
                || ct == UIA_TreeItemControlTypeId
                || ct == UIA_DataItemControlTypeId;
            if allowed {
                if let Ok(name) = el.CurrentName() {
                    let cleaned = clean_phrase(&name.to_string());
                    if !cleaned.is_empty() && cleaned.chars().count() <= 65 {
                        return Some(cleaned);
                    }
                }
            }
        }

        // 3. Fallback to ValuePattern for short input fields
        if let Ok(val_pat) = el.GetCurrentPatternAs::<IUIAutomationValuePattern>(UIA_ValuePatternId)
        {
            if let Ok(val) = val_pat.CurrentValue() {
                let cleaned = clean_phrase(&val.to_string());
                if !cleaned.is_empty() && cleaned.chars().count() <= 50 {
                    return Some(cleaned);
                }
            }
        }
    }
    None
}

fn clean_word(raw: &str) -> String {
    let trimmed = raw.trim().trim_matches(|c: char| {
        c.is_whitespace()
            || matches!(
                c,
                '.' | ',' | ';' | ':' | '!' | '?' | '"' | '\'' | '(' | ')' | '[' | ']'
                    | '{' | '}' | '<' | '>' | '/' | '\\' | '-' | '—' | '–' | '|'
            )
    });
    trimmed.chars().take(60).collect()
}

fn clean_phrase(raw: &str) -> String {
    raw.split_whitespace().collect::<Vec<_>>().join(" ")
}

fn is_translatable_candidate(text: &str) -> bool {
    if text.len() < 2 {
        return false;
    }
    let lower = text.to_lowercase();
    if lower.starts_with("http://") || lower.starts_with("https://") || lower.starts_with("www.") {
        return false;
    }
    let mut latin = 0usize;
    let mut cjk = 0usize;
    for ch in text.chars() {
        if ch.is_ascii_alphabetic() {
            latin += 1;
        } else if ('\u{4E00}'..='\u{9FFF}').contains(&ch) {
            cjk += 1;
        }
    }
    latin >= 2 && cjk <= latin
}

/// 100% Anti-Cheat Safe selection capture:
/// - Never injects synthetic keyboard input (zero keybd_event / SendInput).
/// - Automatically disabled when a fullscreen game is active.
/// - Reads highlighted text via read-only UI Automation TextPattern.GetSelection(),
///   falling back to read-only clipboard text (when user pressed Ctrl+C).
pub fn capture_selected_text_readonly() -> Option<CapturedText> {
    if is_fullscreen_game_active() {
        return None;
    }

    let (x, y) = get_cursor_pos();

    // 1. Try read-only UI Automation TextPattern::GetSelection()
    if let Some(selected) = read_uia_selection() {
        let cleaned = clean_phrase(&selected);
        if !cleaned.is_empty() {
            return Some(CapturedText {
                text: cleaned,
                x,
                y,
            });
        }
    }

    // 2. Fallback: read-only clipboard text (e.g. after user copies from PDF with Ctrl+C)
    if let Some(clip) = read_clipboard_text() {
        let cleaned = clean_phrase(&clip);
        if !cleaned.is_empty() && cleaned.chars().count() <= 300 {
            return Some(CapturedText {
                text: cleaned,
                x,
                y,
            });
        }
    }

    None
}

fn read_uia_selection_with(uia: &IUIAutomation, own_pid: u32) -> Option<String> {
    unsafe {
        let focused = uia.GetFocusedElement().ok()?;
        if let Ok(pid) = focused.CurrentProcessId() {
            if pid as u32 == own_pid {
                return None;
            }
        }
        let text_pat = focused
            .GetCurrentPatternAs::<IUIAutomationTextPattern>(UIA_TextPatternId)
            .ok()?;
        let ranges = text_pat.GetSelection().ok()?;
        let len = ranges.Length().ok()?;
        if len <= 0 {
            return None;
        }
        let first = ranges.GetElement(0).ok()?;
        let bstr = first.GetText(300).ok()?;
        let cleaned = clean_phrase(&bstr.to_string());
        if cleaned.len() >= 2 && cleaned.chars().count() <= 240 {
            Some(cleaned)
        } else {
            None
        }
    }
}

fn read_uia_selection() -> Option<String> {
    unsafe {
        let _ = CoInitializeEx(None, COINIT_APARTMENTTHREADED);
        let own_pid = GetCurrentProcessId();
        let result = CoCreateInstance::<_, IUIAutomation>(
            &CUIAutomation,
            None,
            CLSCTX_INPROC_SERVER,
        )
        .ok()
        .and_then(|uia| read_uia_selection_with(&uia, own_pid));
        CoUninitialize();
        result
    }
}

fn read_clipboard_text() -> Option<String> {
    unsafe {
        if OpenClipboard(None).is_err() {
            return None;
        }
        let result = (|| {
            let handle = GetClipboardData(CF_UNICODETEXT).ok()?;
            let hglobal = HGLOBAL(handle.0);
            let ptr = GlobalLock(hglobal) as *const u16;
            if ptr.is_null() {
                return None;
            }
            let mut len = 0usize;
            while *ptr.add(len) != 0 {
                len += 1;
            }
            let slice = std::slice::from_raw_parts(ptr, len);
            let text = String::from_utf16_lossy(slice);
            let _ = GlobalUnlock(hglobal);
            Some(text)
        })();
        let _ = CloseClipboard();
        result
    }
}
