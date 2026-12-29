#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

mod clientd;

use clientd::{Error, Gallery, Intent, Presented, Result, Sessions, Signal};
use std::{
    sync::{Arc, Mutex},
    time::{Duration, Instant},
};
use tauri::{
    menu::{Menu, MenuItem, PredefinedMenuItem},
    tray::TrayIconBuilder,
    Manager, State, WindowEvent,
};

type Cache = Arc<tokio::sync::Mutex<Option<(Instant, Result<Gallery>)>>>;

#[derive(Default)]
struct Shell {
    sessions: Sessions,
    cache: Cache,
    presented: Mutex<Presented>,
}

// The tray and the gallery share the same bounded local probe. Never
// contact a remote device just to populate status or unknown counters.
async fn refresh(cache: &Cache, force: bool) -> Result<Gallery> {
    let mut last = cache.lock().await;
    if let Some((at, ref result)) = *last {
        if !force && at.elapsed() < Duration::from_secs(1) {
            return result.clone();
        }
    }
    let result = clientd::snapshot().await;
    *last = Some((Instant::now(), result.clone()));
    result
}

#[tauri::command]
async fn gallery(shell: State<'_, Shell>) -> Result<Presented> {
    let current = refresh(&shell.cache, true).await;
    shell
        .presented
        .lock()
        .map_err(|_| Error::Closed)?
        .publish(current)
}

#[tauri::command]
async fn desktop_open(
    window: tauri::WebviewWindow,
    shell: State<'_, Shell>,
    handle: String,
    intent: Intent,
) -> Result<String> {
    shell.sessions.ensure_idle()?;
    // A fresh probe can invalidate a selection, never replace its binding.
    let live = refresh(&shell.cache, true).await;
    if !window.is_visible().unwrap_or(false) {
        return Err(Error::Untrusted);
    }
    let mut presented = shell.presented.lock().map_err(|_| Error::Closed)?;
    let target = match live {
        Ok(live) => presented.resolve(&handle, intent, &live)?,
        Err(error) => {
            *presented = Presented::default();
            return Err(error);
        }
    };
    // A requested intent is never proof of approval. clientd and the device
    // helper authorize each new grant against the authenticated peer.
    shell.sessions.start(target, intent)
}

#[tauri::command]
fn desktop_send(shell: State<'_, Shell>, signal: Signal) -> Result<()> {
    shell.sessions.send(signal)
}

#[tauri::command]
async fn desktop_receive(shell: State<'_, Shell>, session: String) -> Result<Signal> {
    shell.sessions.receive(&session).await
}

#[tauri::command]
async fn desktop_close(shell: State<'_, Shell>, session: String) -> Result<()> {
    shell.sessions.close(&session).await
}

fn labels(result: &Result<Gallery>) -> [String; 3] {
    let (status, pending, tunnels) = match result {
        Ok(g) => ("clientd 已连接", g.pending_approvals, g.active_tunnels),
        Err(Error::Untrusted) => ("身份校验失败", None, None),
        Err(Error::Unsupported) => ("需要更新 clientd", None, None),
        Err(_) => ("clientd 未连接", None, None),
    };
    let count = |n: Option<u32>| n.map_or_else(|| "—".to_owned(), |n| n.to_string());
    [
        status.into(),
        format!("待审批  {}", count(pending)),
        format!("活动隧道  {}", count(tunnels)),
    ]
}

fn show(app: &tauri::AppHandle) {
    if let Some(window) = app.get_webview_window("main") {
        let _ = window.unminimize();
        let _ = window.show();
        let _ = window.set_focus();
    }
}

fn tray(app: &mut tauri::App) -> tauri::Result<()> {
    let item = |text| MenuItem::new(app, text, false, None::<&str>);
    let status = item("正在连接 clientd")?;
    let approvals = item("待审批  —")?;
    let tunnels = item("活动隧道  —")?;
    let show_item = MenuItem::with_id(app, "show", "显示窗口", true, None::<&str>)?;
    let quit = MenuItem::with_id(app, "quit", "退出 wanctl", true, None::<&str>)?;
    let menu = Menu::with_items(
        app,
        &[
            &status,
            &approvals,
            &tunnels,
            &PredefinedMenuItem::separator(app)?,
            &show_item,
            &quit,
        ],
    )?;
    TrayIconBuilder::with_id("wanctl")
        .icon(
            app.default_window_icon()
                .expect("bundled wanctl icon")
                .clone(),
        )
        .tooltip("wanctl")
        .menu(&menu)
        .on_menu_event(|app, event| match event.id.as_ref() {
            "show" => show(app),
            "quit" => {
                app.state::<Shell>().sessions.hide();
                app.exit(0)
            }
            _ => {}
        })
        .build(app)?;
    let cache = app.state::<Shell>().cache.clone();
    tauri::async_runtime::spawn(async move {
        let mut previous = None;
        loop {
            let next = labels(&refresh(&cache, false).await);
            if previous.as_ref() != Some(&next) {
                if status.set_text(&next[0]).is_err()
                    || approvals.set_text(&next[1]).is_err()
                    || tunnels.set_text(&next[2]).is_err()
                {
                    break;
                }
                previous = Some(next);
            }
            tokio::time::sleep(Duration::from_secs(5)).await;
        }
    });
    Ok(())
}

fn main() {
    let app = tauri::Builder::default()
        .manage(Shell::default())
        .setup(|app| {
            tray(app)?;
            Ok(())
        })
        .on_window_event(|window, event| {
            if window.label() != "main" {
                return;
            }
            if let WindowEvent::CloseRequested { api, .. } = event {
                api.prevent_close();
                let _ = window.hide();
                // Only this viewer owns a session. The external clientd and
                // any tunnels outlive the main window and the entire shell.
                window.state::<Shell>().sessions.hide();
            }
        })
        .on_page_load(|webview, _| webview.state::<Shell>().sessions.hide())
        .invoke_handler(tauri::generate_handler![
            gallery,
            desktop_open,
            desktop_send,
            desktop_receive,
            desktop_close
        ])
        .build(tauri::generate_context!())
        .expect("initialize desktop");
    app.run(|_app, event| {
        #[cfg(target_os = "macos")]
        if let tauri::RunEvent::Reopen { .. } = event {
            show(_app)
        }
        #[cfg(not(target_os = "macos"))]
        let _ = event;
    });
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn unknown_counts_are_not_zero() {
        assert!(labels(&Err(Error::Offline))[2].ends_with('—'));
        let mut g = Gallery::default();
        assert!(labels(&Ok(g.clone()))[1].ends_with('—'));
        g.active_tunnels = Some(0);
        g.pending_approvals = Some(2);
        let text = labels(&Ok(g));
        assert!(text[1].ends_with('2') && text[2].ends_with('0'));
    }

    #[test]
    fn only_local_main_gets_typed_commands() {
        let cap: serde_json::Value =
            serde_json::from_str(include_str!("../capabilities/default.json")).unwrap();
        assert_eq!(cap["windows"], serde_json::json!(["main"]));
        assert_eq!(cap["local"], true);
        assert!(cap.get("remote").is_none());
        assert_eq!(
            cap["permissions"],
            serde_json::json!([
                "allow-gallery",
                "allow-desktop-open",
                "allow-desktop-send",
                "allow-desktop-receive",
                "allow-desktop-close"
            ])
        );
        let config: serde_json::Value =
            serde_json::from_str(include_str!("../tauri.conf.json")).unwrap();
        let security = &config["app"]["security"];
        assert_eq!(security["capabilities"], serde_json::json!(["gallery"]));
        let csp = security["csp"].as_str().unwrap();
        assert!(
            csp.contains("default-src 'none'") && !csp.contains("unsafe") && !csp.contains('*')
        );
    }
}
