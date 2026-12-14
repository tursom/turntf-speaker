#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

mod daemon;
mod driver;

use tauri::{
    menu::{Menu, MenuItem},
    tray::{MouseButton, MouseButtonState, TrayIconBuilder, TrayIconEvent},
    AppHandle, Manager, PhysicalPosition, RunEvent, WindowEvent,
};

#[tauri::command]
fn details(app: AppHandle) {
    if let Some(panel) = app.get_webview_window("panel") {
        let _ = panel.hide();
    }
    if let Some(main) = app.get_webview_window("main") {
        let _ = main.unminimize();
        let _ = main.show();
        let _ = main.set_focus();
    }
}

fn show_panel(app: &AppHandle, point: Option<PhysicalPosition<f64>>) -> tauri::Result<()> {
    let Some(panel) = app.get_webview_window("panel") else {
        return Ok(());
    };
    // AppIndicator hosts only deliver menu events. Fall back to the pointer there.
    let point = point.or_else(|| app.cursor_position().ok());
    if let Some((p, monitor)) =
        point.and_then(|p| Some((p, app.monitor_from_point(p.x, p.y).ok()??)))
    {
        let area = monitor.work_area();
        let size = panel.outer_size()?;
        let gap = (8.0 * monitor.scale_factor()) as i32;
        let left = area.position.x + gap;
        let top = area.position.y + gap;
        let right = area.position.x + area.size.width as i32 - size.width as i32 - gap;
        let bottom = area.position.y + area.size.height as i32 - size.height as i32 - gap;
        let x = p.x as i32 - size.width as i32 / 2;
        let y = if p.y as i32 + gap <= bottom {
            p.y as i32 + gap
        } else {
            p.y as i32 - size.height as i32 - gap
        };
        panel.set_position(PhysicalPosition::new(
            x.clamp(left, right.max(left)),
            y.clamp(top, bottom.max(top)),
        ))?;
    } else {
        panel.center()?;
    }
    panel.show()?;
    panel.set_focus()
}

fn setup(app: &mut tauri::App) -> Result<(), Box<dyn std::error::Error>> {
    #[cfg(target_os = "macos")]
    app.set_activation_policy(tauri::ActivationPolicy::Accessory);

    // libappindicator-sys panics on first access if neither runtime is installed.
    #[cfg(target_os = "linux")]
    {
        let indicator = [
            "libayatana-appindicator3.so.1",
            "libappindicator3.so.1",
            "libayatana-appindicator3.so",
            "libappindicator3.so",
        ]
        .into_iter()
        .find_map(|name| {
            // SAFETY: same system GTK libraries and main thread as tray-icon.
            unsafe { libloading::Library::new(name).ok() }
        });
        if indicator.is_none() {
            app.get_webview_window("main")
                .unwrap()
                .set_skip_taskbar(false)?;
            return Ok(());
        }
    }

    let panel = MenuItem::with_id(app, "panel", "Quick controls", true, None::<&str>)?;
    let open = MenuItem::with_id(app, "details", "Details & settings", true, None::<&str>)?;
    let quit = MenuItem::with_id(app, "quit", "Quit Turntf Speaker", true, None::<&str>)?;
    let menu = Menu::with_items(app, &[&panel, &open, &quit])?;
    TrayIconBuilder::with_id("speaker")
        .icon(app.default_window_icon().unwrap().clone())
        .tooltip("Turntf Speaker")
        .menu(&menu)
        .show_menu_on_left_click(false)
        .on_menu_event(|app, event| match event.id().as_ref() {
            "panel" => {
                let _ = show_panel(app, None);
            }
            "details" => details(app.clone()),
            "quit" => daemon::quit(app.clone()),
            _ => (),
        })
        .on_tray_icon_event(|tray, event| {
            if let TrayIconEvent::Click {
                button: MouseButton::Left,
                button_state: MouseButtonState::Up,
                position,
                ..
            } = event
            {
                let _ = show_panel(tray.app_handle(), Some(position));
            }
        })
        .build(app)?;
    Ok(())
}

fn main() -> anyhow::Result<()> {
    // The CLI launches `current_exe run --foreground`. Dispatch before single-instance
    // registration and before initializing any GUI (including on headless hosts).
    if std::env::args_os().nth(1).is_some() {
        return tokio::runtime::Runtime::new()?.block_on(speaker_daemon::cli());
    }
    tauri::Builder::default()
        .plugin(tauri_plugin_single_instance::init(|app, _, _| {
            details(app.clone())
        }))
        .manage(daemon::Control::default())
        .setup(setup)
        .invoke_handler(tauri::generate_handler![
            details,
            daemon::daemon,
            daemon::quit,
            driver::missing_driver,
            driver::install_driver
        ])
        .on_window_event(|window, event| match event {
            WindowEvent::CloseRequested { api, .. } => {
                api.prevent_close();
                if window.label() == "main" && window.app_handle().tray_by_id("speaker").is_none() {
                    let _ = window.minimize();
                } else {
                    let _ = window.hide();
                }
            }
            WindowEvent::Focused(false) if window.label() == "panel" => {
                let _ = window.hide();
            }
            _ => (),
        })
        .build(tauri::generate_context!())?
        .run(|app, event| {
            if let RunEvent::ExitRequested {
                api, code: None, ..
            } = event
            {
                api.prevent_exit();
                daemon::quit(app.clone());
            }
        });
    Ok(())
}
