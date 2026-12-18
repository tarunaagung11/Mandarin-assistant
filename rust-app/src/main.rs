#![windows_subsystem = "windows"]

mod win_cursor;

use std::io::{BufRead, BufReader};
use std::os::windows::process::CommandExt;
use std::process::{Child, Command, Stdio};
use std::sync::{
    atomic::{AtomicBool, AtomicU8, Ordering},
    Arc, Mutex,
};
use std::thread;
use std::time::Instant;

use global_hotkey::{
    hotkey::{Code, HotKey, Modifiers},
    GlobalHotKeyEvent, GlobalHotKeyManager, HotKeyState,
};
use tao::{
    dpi::{LogicalPosition, LogicalSize, PhysicalPosition},
    event::{Event, WindowEvent},
    event_loop::{ControlFlow, EventLoopBuilder},
    platform::windows::WindowExtWindows,
    window::{Icon as WindowIcon, WindowBuilder},
};
use tray_icon::{
    menu::{Menu, MenuEvent, MenuItem, PredefinedMenuItem},
    Icon, TrayIconBuilder,
};
use wry::WebViewBuilder;

use win_cursor::{
    acquire_single_instance, apply_borderless_overlay_style, apply_dark_titlebar,
    capture_selected_text_readonly, get_screen_size, resize_overlay_hwnd, spawn_hover_watcher,
    CapturedText, PopupTrackState, MODE_ALT, MODE_AUTO, MODE_OFF,
};

const POPUP_HTML: &str = include_str!("../ui/popup.html");
const DASHBOARD_HTML: &str = include_str!("../ui/dashboard.html");
const ICON_64_RGBA: &[u8] = include_bytes!("../assets/icon_64.rgba");
const CREATE_NO_WINDOW: u32 = 0x08000000;

#[derive(Debug)]
enum UserEvent {
    Captured(CapturedText),
    GamePauseChanged(bool),
    HidePopup,
    DragPopup,
    ResizePopup(f64),
    SetPinned(bool),
    SetEnabled(bool),
    ToggleEnabled,
    SetMode(u8),
    SetAutoSelect(bool),
    SetAutoSpeak(bool),
    VocabChanged,
    ShowDashboard,
    ExitApp,
}

fn find_engine_binary() -> std::path::PathBuf {
    let mut candidates: Vec<std::path::PathBuf> = Vec::new();
    if let Ok(exe) = std::env::current_exe() {
        if let Some(dir) = exe.parent() {
            candidates.push(dir.join("mandarin-engine.exe"));
            candidates.push(dir.join("dist").join("mandarin-engine.exe"));
            if let Some(p1) = dir.parent() {
                if let Some(p2) = p1.parent() {
                    if let Some(repo_root) = p2.parent() {
                        candidates.push(repo_root.join("dist").join("mandarin-engine.exe"));
                    }
                }
            }
        }
    }
    if let Ok(cwd) = std::env::current_dir() {
        candidates.push(cwd.join("mandarin-engine.exe"));
        candidates.push(cwd.join("dist").join("mandarin-engine.exe"));
        if let Some(parent) = cwd.parent() {
            candidates.push(parent.join("dist").join("mandarin-engine.exe"));
        }
    }

    for path in candidates {
        if path.exists() {
            return path;
        }
    }
    std::path::PathBuf::from("mandarin-engine.exe")
}

fn spawn_go_engine() -> (Option<Child>, u16) {
    let engine_path = find_engine_binary();

    let mut cmd = Command::new(&engine_path);
    cmd.arg("--port=18765")
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .creation_flags(CREATE_NO_WINDOW);

    match cmd.spawn() {
        Ok(mut child) => {
            let mut port: u16 = 18765;
            if let Some(stdout) = child.stdout.take() {
                let mut reader = BufReader::new(stdout);
                let mut line = String::new();
                if reader.read_line(&mut line).is_ok() {
                    if let Some(rest) = line.trim().strip_prefix("READY:") {
                        if let Ok(p) = rest.parse::<u16>() {
                            port = p;
                        }
                    }
                }
            }
            (Some(child), port)
        }
        Err(_) => (None, 18765),
    }
}

fn create_tray_icon() -> Icon {
    Icon::from_rgba(ICON_64_RGBA.to_vec(), 64, 64).expect("valid tray icon")
}

fn create_window_icon() -> WindowIcon {
    WindowIcon::from_rgba(ICON_64_RGBA.to_vec(), 64, 64).expect("valid window icon")
}

fn main() {
    let _instance_guard = match acquire_single_instance() {
        Some(h) => h,
        None => return,
    };

    let (mut engine_child, engine_port) = spawn_go_engine();

    let event_loop = EventLoopBuilder::<UserEvent>::with_user_event().build();
    let proxy = event_loop.create_proxy();

    let assistant_enabled = Arc::new(AtomicBool::new(true));
    let hover_mode = Arc::new(AtomicU8::new(MODE_AUTO));
    let auto_select = Arc::new(AtomicBool::new(true));
    let popup_state = Arc::new(Mutex::new(PopupTrackState::default()));

    // Dashboard Window with native Windows dark titlebar & embedded app icon
    let dashboard_window = WindowBuilder::new()
        .with_title("Asisten Mandarin")
        .with_window_icon(Some(create_window_icon()))
        .with_inner_size(LogicalSize::new(500.0, 660.0))
        .with_min_inner_size(LogicalSize::new(430.0, 540.0))
        .build(&event_loop)
        .expect("failed to create dashboard window");
    apply_dark_titlebar(dashboard_window.hwnd());

    let dash_proxy = proxy.clone();
    let dashboard_webview = WebViewBuilder::new()
        .with_background_color((17, 19, 24, 255))
        .with_html(DASHBOARD_HTML)
        .with_initialization_script(&format!(
            "window.addEventListener('DOMContentLoaded', () => window.__initEngine({}));",
            engine_port
        ))
        .with_ipc_handler(move |req| {
            let msg = req.body();
            if let Some(b) = msg.strip_prefix("set_enabled:") {
                let _ = dash_proxy.send_event(UserEvent::SetEnabled(b == "true"));
            } else if let Some(m) = msg.strip_prefix("set_mode:") {
                let code = match m {
                    "alt" => MODE_ALT,
                    "off" => MODE_OFF,
                    _ => MODE_AUTO,
                };
                let _ = dash_proxy.send_event(UserEvent::SetMode(code));
            } else if let Some(b) = msg.strip_prefix("set_auto_select:") {
                let _ = dash_proxy.send_event(UserEvent::SetAutoSelect(b == "true"));
            } else if let Some(b) = msg.strip_prefix("set_auto_speak:") {
                let _ = dash_proxy.send_event(UserEvent::SetAutoSpeak(b == "true"));
            }
        })
        .build(&dashboard_window)
        .expect("failed to build dashboard webview");

    // Floating Overlay Popup (true WS_POPUP borderless, native Win11 rounded corners & dark border)
    let popup_window = WindowBuilder::new()
        .with_title("Mandarin Overlay")
        .with_decorations(false)
        .with_resizable(false)
        .with_always_on_top(true)
        .with_visible(false)
        .with_focused(false)
        .with_inner_size(LogicalSize::new(382.0, 184.0))
        .build(&event_loop)
        .expect("failed to create popup window");
    apply_borderless_overlay_style(popup_window.hwnd());

    let popup_proxy = proxy.clone();
    let popup_webview = WebViewBuilder::new()
        .with_background_color((19, 21, 26, 255))
        .with_html(POPUP_HTML)
        .with_initialization_script(&format!(
            "window.addEventListener('DOMContentLoaded', () => window.__initEngine({}));",
            engine_port
        ))
        .with_ipc_handler(move |req| {
            let msg = req.body();
            if let Some(h_str) = msg.strip_prefix("resize_popup:") {
                if let Ok(h) = h_str.parse::<f64>() {
                    let clamped = h.clamp(120.0, 560.0);
                    let _ = popup_proxy.send_event(UserEvent::ResizePopup(clamped));
                }
                return;
            }
            if let Some(p_str) = msg.strip_prefix("pin_popup:") {
                let _ = popup_proxy.send_event(UserEvent::SetPinned(p_str == "true"));
                return;
            }
            match msg.as_str() {
                "hide_popup" => {
                    let _ = popup_proxy.send_event(UserEvent::HidePopup);
                }
                "drag_popup" => {
                    let _ = popup_proxy.send_event(UserEvent::DragPopup);
                }
                "vocab_changed" => {
                    let _ = popup_proxy.send_event(UserEvent::VocabChanged);
                }
                _ => {}
            }
        })
        .build(&popup_window)
        .expect("failed to build popup webview");

    // System Tray Icon & Menu
    let tray_menu = Menu::new();
    let item_open = MenuItem::new("Buka Asisten Mandarin", true, None);
    let item_toggle = MenuItem::new("Aktifkan / Nonaktifkan (Alt+Shift+M)", true, None);
    let item_auto = MenuItem::new("Mode: Hover Otomatis", true, None);
    let item_alt = MenuItem::new("Mode: Tahan Alt + Hover", true, None);
    let item_off = MenuItem::new("Mode: Nonaktif (Hanya Alt+Q)", true, None);
    let item_exit = MenuItem::new("Keluar", true, None);
    let _ = tray_menu.append(&item_open);
    let _ = tray_menu.append(&item_toggle);
    let _ = tray_menu.append(&PredefinedMenuItem::separator());
    let _ = tray_menu.append(&item_auto);
    let _ = tray_menu.append(&item_alt);
    let _ = tray_menu.append(&item_off);
    let _ = tray_menu.append(&PredefinedMenuItem::separator());
    let _ = tray_menu.append(&item_exit);

    let _tray_icon = TrayIconBuilder::new()
        .with_tooltip("Asisten Mandarin (Hover / Blok Teks / Alt+Q · Anti-Cheat Safe)")
        .with_icon(create_tray_icon())
        .with_menu(Box::new(tray_menu))
        .build()
        .expect("failed to create tray icon");

    let id_open = item_open.id().clone();
    let id_toggle = item_toggle.id().clone();
    let id_auto = item_auto.id().clone();
    let id_alt = item_alt.id().clone();
    let id_off = item_off.id().clone();
    let id_exit = item_exit.id().clone();

    let tray_proxy = proxy.clone();
    thread::spawn(move || {
        let rx = MenuEvent::receiver();
        while let Ok(ev) = rx.recv() {
            if ev.id == id_open {
                let _ = tray_proxy.send_event(UserEvent::ShowDashboard);
            } else if ev.id == id_toggle {
                let _ = tray_proxy.send_event(UserEvent::ToggleEnabled);
            } else if ev.id == id_auto {
                let _ = tray_proxy.send_event(UserEvent::SetMode(MODE_AUTO));
            } else if ev.id == id_alt {
                let _ = tray_proxy.send_event(UserEvent::SetMode(MODE_ALT));
            } else if ev.id == id_off {
                let _ = tray_proxy.send_event(UserEvent::SetMode(MODE_OFF));
            } else if ev.id == id_exit {
                let _ = tray_proxy.send_event(UserEvent::ExitApp);
            }
        }
    });

    // Global Hotkeys:
    // - Alt + Q: read-only UIA selection + clipboard translate (zero input injection)
    // - Alt + Shift + M: toggle assistant Aktif / Nonaktif
    let hotkey_manager = GlobalHotKeyManager::new().ok();
    let alt_q = HotKey::new(Some(Modifiers::ALT), Code::KeyQ);
    let alt_shift_m = HotKey::new(Some(Modifiers::ALT | Modifiers::SHIFT), Code::KeyM);
    if let Some(ref mgr) = hotkey_manager {
        let _ = mgr.register(alt_q);
        let _ = mgr.register(alt_shift_m);
    }

    let hk_proxy = proxy.clone();
    let hk_enabled = assistant_enabled.clone();
    let alt_q_id = alt_q.id();
    let toggle_hk_id = alt_shift_m.id();
    thread::spawn(move || {
        let rx = GlobalHotKeyEvent::receiver();
        while let Ok(ev) = rx.recv() {
            if ev.state != HotKeyState::Pressed {
                continue;
            }
            if ev.id == toggle_hk_id {
                let _ = hk_proxy.send_event(UserEvent::ToggleEnabled);
            } else if ev.id == alt_q_id && hk_enabled.load(Ordering::Relaxed) {
                let p = hk_proxy.clone();
                thread::spawn(move || {
                    if let Some(cap) = capture_selected_text_readonly() {
                        let _ = p.send_event(UserEvent::Captured(cap));
                    }
                });
            }
        }
    });

    // Start Anti-Cheat Safe Windows UI Automation Hover, Selection & Smart Auto-Dismiss Watcher
    let hover_proxy = proxy.clone();
    let game_proxy = proxy.clone();
    let hide_proxy = proxy.clone();
    spawn_hover_watcher(
        assistant_enabled.clone(),
        hover_mode.clone(),
        auto_select.clone(),
        popup_window.hwnd(),
        popup_state.clone(),
        move |cap| {
            let _ = hover_proxy.send_event(UserEvent::Captured(cap));
        },
        move |paused| {
            let _ = game_proxy.send_event(UserEvent::GamePauseChanged(paused));
        },
        move || {
            let _ = hide_proxy.send_event(UserEvent::HidePopup);
        },
    );

    let dashboard_id = dashboard_window.id();

    event_loop.run(move |event, _, control_flow| {
        *control_flow = ControlFlow::Wait;

        match event {
            Event::WindowEvent {
                window_id,
                event: WindowEvent::CloseRequested,
                ..
            } => {
                if window_id == dashboard_id {
                    dashboard_window.set_visible(false);
                } else {
                    popup_window.set_visible(false);
                }
            }

            Event::UserEvent(user_ev) => match user_ev {
                UserEvent::Captured(cap) => {
                    let (sw, sh) = get_screen_size();
                    let pw = 382;
                    let ph = 224;
                    let mut x = cap.x + 14;
                    let mut y = cap.y + 18;
                    if x + pw > sw {
                        x = (cap.x - pw - 12).max(8);
                    }
                    if y + ph > sh {
                        y = (cap.y - ph - 12).max(8);
                    }
                    popup_window.set_outer_position(PhysicalPosition::new(x, y));
                    popup_window.set_visible(true);

                    if let Ok(mut st) = popup_state.lock() {
                        st.visible = true;
                        st.origin_x = cap.x;
                        st.origin_y = cap.y;
                        st.shown_at = Instant::now();
                        st.entered_popup = false;
                        st.left_since = None;
                    }

                    if let Ok(json_text) = serde_json::to_string(&cap.text) {
                        let js = format!("window.__translateWord({});", json_text);
                        let _ = popup_webview.evaluate_script(&js);
                    }
                }

                UserEvent::GamePauseChanged(paused) => {
                    if paused {
                        popup_window.set_visible(false);
                        if let Ok(mut st) = popup_state.lock() {
                            st.visible = false;
                            st.left_since = None;
                        }
                    }
                    let _ = dashboard_webview
                        .evaluate_script(&format!("window.__setGamePaused({});", paused));
                }

                UserEvent::HidePopup => {
                    popup_window.set_visible(false);
                    if let Ok(mut st) = popup_state.lock() {
                        st.visible = false;
                        st.left_since = None;
                    }
                }

                UserEvent::SetPinned(pinned) => {
                    if let Ok(mut st) = popup_state.lock() {
                        st.pinned = pinned;
                        st.left_since = None;
                    }
                }

                UserEvent::DragPopup => {
                    let _ = popup_window.drag_window();
                }

                UserEvent::ResizePopup(h) => {
                    let scale = popup_window.scale_factor();
                    let phys_w = (382.0 * scale).round() as i32;
                    let phys_h = (h * scale).round() as i32;
                    resize_overlay_hwnd(popup_window.hwnd(), phys_w, phys_h);
                    popup_window.set_inner_size(LogicalSize::new(382.0, h));
                    let _ = popup_webview.set_bounds(wry::Rect {
                        position: LogicalPosition::new(0.0, 0.0).into(),
                        size: LogicalSize::new(382.0, h).into(),
                    });
                }

                UserEvent::SetEnabled(val) => {
                    assistant_enabled.store(val, Ordering::Relaxed);
                    if !val {
                        popup_window.set_visible(false);
                        if let Ok(mut st) = popup_state.lock() {
                            st.visible = false;
                            st.left_since = None;
                        }
                    }
                    let _ = dashboard_webview
                        .evaluate_script(&format!("window.__setEnabledUI({});", val));
                }

                UserEvent::ToggleEnabled => {
                    let next = !assistant_enabled.load(Ordering::Relaxed);
                    assistant_enabled.store(next, Ordering::Relaxed);
                    if !next {
                        popup_window.set_visible(false);
                        if let Ok(mut st) = popup_state.lock() {
                            st.visible = false;
                            st.left_since = None;
                        }
                    }
                    let _ = dashboard_webview
                        .evaluate_script(&format!("window.__setEnabledUI({});", next));
                }

                UserEvent::SetAutoSelect(val) => {
                    auto_select.store(val, Ordering::Relaxed);
                }

                UserEvent::SetMode(code) => {
                    hover_mode.store(code, Ordering::Relaxed);
                    let mode_str = match code {
                        MODE_ALT => "alt",
                        MODE_OFF => "off",
                        _ => "auto",
                    };
                    let _ = dashboard_webview
                        .evaluate_script(&format!("window.__setModeUI('{}');", mode_str));
                }

                UserEvent::SetAutoSpeak(val) => {
                    let _ = popup_webview
                        .evaluate_script(&format!("window.__setAutoSpeak({});", val));
                }

                UserEvent::VocabChanged => {
                    let _ = dashboard_webview.evaluate_script("window.__reloadVocab();");
                }

                UserEvent::ShowDashboard => {
                    dashboard_window.set_visible(true);
                    dashboard_window.set_focus();
                }

                UserEvent::ExitApp => {
                    if let Some(ref mut child) = engine_child {
                        let _ = child.kill();
                    }
                    *control_flow = ControlFlow::Exit;
                }
            },

            _ => {}
        }
    });
}
