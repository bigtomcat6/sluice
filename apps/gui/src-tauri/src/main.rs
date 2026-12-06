mod autostart;
#[cfg(debug_assertions)]
mod c3_probe;
#[cfg(debug_assertions)]
mod c4_probe;
#[cfg(debug_assertions)]
mod c4_trial;
mod control;
mod core;
mod error;
#[cfg(debug_assertions)]
mod g0_probe;
#[cfg(debug_assertions)]
mod g1_probe;
#[cfg(debug_assertions)]
mod g2_probe;
#[cfg(debug_assertions)]
mod lifecycle_probe;
mod manager;
mod opencode;
mod opencode_picker;
mod paths;
#[cfg(debug_assertions)]
mod privacy_probe;
mod quota_auth;
mod reminders;
mod services;
mod settings;
mod strict;
mod tray;
#[cfg(target_os = "macos")]
mod update;
mod usage_export;

use tauri::{
    menu::{Menu, MenuItem, PredefinedMenuItem, Submenu},
    Manager, RunEvent, WindowEvent,
};

/// Closing the main window quits only when the dedicated local preference is
/// exactly `true`. A missing store or any read failure retains the
/// pre-lightweight hide behavior.
fn main_window_close_exits(lightweight_mode: Option<bool>) -> bool {
    lightweight_mode == Some(true)
}

fn main() {
    // This runs before Tauri Builder, plugins, settings, token/control clients
    // and any window. Only debug builds contain this test-only managed
    // acceptance entry; it exits the process instead of opening a WebView.
    #[cfg(debug_assertions)]
    if let Some(code) = opencode::managed::managed_probe::entry() {
        std::process::exit(code);
    }
    #[cfg(debug_assertions)]
    let fixture = lifecycle_probe::Guard::entry().expect("lifecycle_fixture_invalid");
    let mut context = tauri::generate_context!();
    #[cfg(debug_assertions)]
    lifecycle_probe::guard_identifier(&context.config().identifier, fixture.is_some())
        .expect("lifecycle_fixture_context_missing");
    #[cfg(debug_assertions)]
    if let Some(guard) = &fixture {
        guard
            .guard_config(context.config())
            .expect("lifecycle_fixture_config_invalid");
        context.config_mut().app.app_directories_override = Some(
            tauri::utils::config::AppDirectoriesOverride::Root(guard.config_dir()),
        );
    }
    #[cfg(debug_assertions)]
    let privacy = privacy_probe::Guard::activate(context.config()).expect("privacy_trial_invalid");
    #[cfg(debug_assertions)]
    let native_trial = privacy.is_some();
    #[cfg(not(debug_assertions))]
    let native_trial = false;
    let builder = tauri::Builder::default();
    #[cfg(debug_assertions)]
    let fixture_active = fixture.is_some();
    #[cfg(not(debug_assertions))]
    let fixture_active = false;
    // The fixture never initializes the real LaunchAgent integration.
    let builder = if fixture_active || native_trial {
        builder
    } else {
        builder.plugin(tauri_plugin_autostart::init(
            tauri_plugin_autostart::MacosLauncher::LaunchAgent,
            Some(vec!["--hidden"]),
        ))
    };
    let builder=builder
        .plugin(tauri_plugin_notification::init())
        .setup(move |app| {
            #[cfg(debug_assertions)]
            if let Some(guard)=&fixture {
                guard.setup(app).map_err(|_|std::io::Error::other("lifecycle_fixture_invalid"))?;
                app.manage(guard.clone());
                if guard.entry_mode()==lifecycle_probe::Entry::PathsOnly {
                    guard.record("paths_only",guard.paths_receipt(app).map_err(|_|std::io::Error::other("lifecycle_fixture_invalid"))?).map_err(|_|std::io::Error::other("lifecycle_fixture_invalid"))?;
                    app.handle().exit(0);
                    return Ok(());
                }
                app.add_capability(r#"{"identifier":"lifecycle-fixture","windows":["main"],"permissions":["allow-lifecycle-probe"]}"#)?;
                lifecycle_probe::create_window(app.handle(),guard).map_err(|_|std::io::Error::other("lifecycle_fixture_window_invalid"))?;
                return Ok(());
            }
            app.manage(autostart::Fixture::default());
            app.manage(opencode::Plans::default());
            app.manage(opencode::managed::PlansState::default());
            app.manage(opencode::managed::AccountsState::default());
            #[cfg(debug_assertions)]
            if g0_probe::enabled() {
                app.add_capability(r#"{"identifier":"g0-probe","windows":["main"],"permissions":["allow-g0-probe-report"]}"#)?;
            }
            let home = app.path().home_dir().map_err(|_| std::io::Error::other("settings_invalid"))?;
            let config_dir = app.path().app_config_dir().map_err(|_| std::io::Error::other("settings_invalid"))?;
            let log_dir = app.path().app_log_dir().map_err(|_| std::io::Error::other("io"))?;
            #[cfg(debug_assertions)]
            let (home,config_dir,log_dir)=if let Some(guard)=&privacy {
                if home!=guard.home() || config_dir!=guard.app_config() {return Err(std::io::Error::other("privacy_trial_location").into())}
                privacy_probe::prepare(app,guard.clone()).map_err(std::io::Error::other)?;
                (guard.home(),guard.app_config(),guard.logs())
            } else {(home,config_dir,log_dir)};
            #[cfg(debug_assertions)]
            let trial = c4_trial::prepare(app, &home, &config_dir, &log_dir)
                .map_err(|_| std::io::Error::other("c4_trial_invalid"))?;
            #[cfg(debug_assertions)]
            let trial_window = trial.is_some();
            #[cfg(debug_assertions)]
            c4_probe::prepare(app, trial.as_ref()).map_err(std::io::Error::other)?;
            #[cfg(debug_assertions)]
            c3_probe::prepare(app, &home, &config_dir, &log_dir).map_err(std::io::Error::other)?;
            #[cfg(debug_assertions)]
            g1_probe::prepare(app, &home, &config_dir, &log_dir);
            #[cfg(debug_assertions)]
            g2_probe::prepare(app, &home, &config_dir, &log_dir);
            let executable = std::env::current_exe()?;
            let runtime = manager::Runtime::discover(home.clone(), &executable);
            let core = std::sync::Arc::new(core::CoreManager::from_runtime(runtime));
            #[cfg(target_os = "macos")]
            let updater_config_dir = config_dir.clone();
            let reminders_dir = config_dir.clone();
            let settings = settings::SettingsStore::new(home, config_dir, core.clone())
                .with_executable(executable);
            #[cfg(debug_assertions)]
            let settings = settings.with_trial(trial);
            #[cfg(debug_assertions)]
            let settings = settings.with_privacy(privacy.clone());
            let settings = std::sync::Arc::new(settings);
            // Trial guard runs before token reads, ControlClient construction or App mount.
            #[cfg(debug_assertions)]
            if std::env::var_os("GUI_C4_TRIAL_ROOT").is_some() {
                settings.get().map_err(|_| std::io::Error::other("c4_trial_invalid"))?;
            }
            #[cfg(debug_assertions)]
            if let Some(mode) = c3_probe::mode(app.handle()) {
                let home = app.path().home_dir().map_err(|_| std::io::Error::other("c3_probe_invalid"))?;
                c3_probe::guard_settings(&settings.get().map_err(|_| std::io::Error::other("c3_probe_invalid"))?, &home, &mode).map_err(std::io::Error::other)?;
                app.add_capability(r#"{"identifier":"c3-probe","windows":["main"],"permissions":["allow-c3-probe"]}"#)?;
            }
            #[cfg(debug_assertions)]
            if g1_probe::mode(app.handle()).is_some() {
                g1_probe::guard_settings(&settings.get().map_err(|_| std::io::Error::other("settings_invalid"))?);
                app.add_capability(r#"{"identifier":"g1-probe","windows":["main"],"permissions":["allow-g1-probe"]}"#)?;
            }
            #[cfg(debug_assertions)]
            if g2_probe::mode(app.handle()).is_some() {
                let value = settings.get().map_err(|_| std::io::Error::other("settings_invalid"))?;
                g1_probe::guard_settings(&value);
                assert_eq!(value.auto_start_core, matches!(g2_probe::mode(app.handle()).as_deref(), Some("auto" | "external")));
                app.add_capability(r#"{"identifier":"g2-probe","windows":["main"],"permissions":["allow-g2-probe"]}"#)?;
            }
            let control = control::ControlClient::new(settings.clone()).map_err(|_| std::io::Error::other("io"))?;
            let usage_export = usage_export::UsageExportManager::new(control.clone());
            control.set_identity_observer(usage_export.epoch_observer());
            settings.set_identity_transition_observer(control.identity_transition_observer());
            let reminder_settings = settings.clone();
            app.manage(settings);
            app.manage(control);
            app.manage(usage_export);
            app.manage(core.clone());
            let reminders = reminders::Reminders::new(
                &reminders_dir,
                reminders::backend(app.handle().clone()),
            );
            app.manage(reminders.clone());
            {
                use tauri_plugin_notification::NotificationExt;
                let notification_app = app.handle().clone();
                let _ = app.notification().on_action(move |action| {
                    reminders::on_notification_action(&notification_app, action.action_id());
                });
            }
            #[cfg(debug_assertions)]
            let probe_active = ["GUI_C3_PROBE", "GUI_C4_TRIAL_ROOT", "GUI_G1_PROBE", "GUI_G2_PROBE"]
                .iter()
                .any(|name| std::env::var_os(name).is_some());
            #[cfg(not(debug_assertions))]
            let probe_active = false;
            #[cfg(target_os = "macos")]
            {
                let allowed = !native_trial && !probe_active
                    && std::env::var_os("ROUTER_TEST_INSTANCE").is_none();
                #[cfg(debug_assertions)]
                let allowed = allowed && !g0_probe::enabled();
                update::manage(app.handle(), &updater_config_dir, allowed)?;
            }
            if !native_trial {
            if !probe_active {
                // Authority bootstrap performs bounded synchronous IPC and a
                // verified manager spawn. Never run that on the Tauri setup/UI
                // thread; the renderer presents unknown until the readiness
                // observation arrives.
                let startup_core = core.clone();
                let startup_app = app.handle().clone();
                std::thread::spawn(move || {
                    if let Err(error) = startup_core.startup() {
                        eprintln!("manager authority is not established: {}", error.code);
                    }
                    #[cfg(target_os = "macos")]
                    update::resume_in_background(startup_app.clone());
                    core::monitor(&startup_core, startup_app);
                });
            } else {
                core::monitor(&core, app.handle().clone());
            }
            if !probe_active {
                reminders::start(app.handle().clone(), reminder_settings);
            }
            tray::setup(app.handle())?;
            }
            #[cfg(debug_assertions)]
            if let Some(guard)=&privacy {
                guard.check().map_err(|_|std::io::Error::other("privacy_trial_invalid"))?;
                let config=app.config().app.windows.first().ok_or_else(||std::io::Error::other("privacy_trial_window"))?;
                let script=privacy_probe::initialization(guard).map_err(std::io::Error::other)?;
                tauri::WebviewWindowBuilder::from_config(app.handle(),config)?.incognito(true).data_directory(guard.webview()).initialization_script(script).build()?;
            }
            #[cfg(debug_assertions)]
            if trial_window {
                let config = c4_trial::window_config(app.config())
                    .map_err(|_| std::io::Error::other("c4_trial_invalid"))?;
                tauri::WebviewWindowBuilder::from_config(app.handle(), config)?.build()?;
            }
            Ok(())
        })
        .on_page_load(|webview, payload| {
            if webview.label() == "main" {
                #[cfg(debug_assertions)]
                if payload.event()==tauri::webview::PageLoadEvent::Started{privacy_probe::document_started(webview.app_handle(),payload.url());}
                if let Some(control) = webview.try_state::<control::ControlClient>() {
                    if control.page_load(payload.event()).is_err() {
                        eprintln!("failed to cancel old document control requests");
                    }
                }
                if matches!(payload.event(), tauri::webview::PageLoadEvent::Started) {
                    if let Some(manager) =
                        webview.try_state::<usage_export::UsageExportManager>()
                    {
                        let join = match manager.cancel_all_captured() {
                            Ok(join) => join,
                            Err(_) => {
                                eprintln!("failed to cancel old document usage export");
                                None
                            }
                        };
                        if let Some(join) = join {
                            tauri::async_runtime::spawn(async move {
                                let _ = join.wait().await;
                            });
                        }
                    }
                }
                #[cfg(debug_assertions)]
                if payload.event() == tauri::webview::PageLoadEvent::Finished {
                    if let Some(window) = webview.app_handle().get_webview_window("main") {
                        lifecycle_probe::inject(&window);
                        g1_probe::inject(&window);
                        g2_probe::inject(&window);
                        c3_probe::inject(&window);
                        c4_probe::inject(&window);
                    }
                }
            }
        })
        .menu(|app| {
            let quit =
                MenuItem::with_id(app, "quit", "退出 Sluice", true, Some("CmdOrCtrl+Q"))?;
            // Replacing Tauri's default menu also drops its native Edit items, which own
            // the responder selectors behind Cmd+C/V/X/A/Z. Keep those predefined actions.
            let edit = Submenu::with_items(
                app,
                "编辑",
                true,
                &[
                    &PredefinedMenuItem::undo(app, Some("撤销"))?,
                    &PredefinedMenuItem::redo(app, Some("重做"))?,
                    &PredefinedMenuItem::separator(app)?,
                    &PredefinedMenuItem::cut(app, Some("剪切"))?,
                    &PredefinedMenuItem::copy(app, Some("复制"))?,
                    &PredefinedMenuItem::paste(app, Some("粘贴"))?,
                    &PredefinedMenuItem::separator(app)?,
                    &PredefinedMenuItem::select_all(app, Some("全选"))?,
                ],
            )?;
            Menu::with_items(
                app,
                &[
                    &Submenu::with_items(app, "Sluice", true, &[&quit])?,
                    &edit,
                ],
            )
        })
        .on_menu_event(|app, event| {
            if event.id().as_ref() == "quit" {
                #[cfg(debug_assertions)]
                if g0_probe::enabled() {
                    eprintln!("G0 menu quit intercepted (probe)");
                    return;
                }
                core::request_exit(app);
            }
        })
        .on_window_event(|window, event| {
            if window.label() == "main" && matches!(event, WindowEvent::Destroyed) {
                if let Some(control) = window.try_state::<control::ControlClient>() {
                    if control.cancel_all().is_err() {
                        eprintln!("failed to cancel destroyed window control requests");
                    }
                }
                if let Some(manager) = window.try_state::<usage_export::UsageExportManager>() {
                    let join = match manager.cancel_all_captured() {
                        Ok(join) => join,
                        Err(_) => {
                            eprintln!("failed to cancel destroyed window usage export");
                            None
                        }
                    };
                    if let Some(join) = join {
                        tauri::async_runtime::spawn(async move {
                            let _ = join.wait().await;
                        });
                    }
                }
            }
            if let WindowEvent::CloseRequested { api, .. } = event {
                api.prevent_close();
                if window.label() == "main" {
                    // This decision is local-only: read the dedicated
                    // preference file, never manager IPC or the shared settings
                    // cache, so closing stays responsive while Core, the
                    // manager or the settings cache are unavailable.
                    let lightweight_mode = window
                        .try_state::<std::sync::Arc<settings::SettingsStore>>()
                        .and_then(|store| store.lightweight_mode().ok());
                    if main_window_close_exits(lightweight_mode) {
                        // Reuse the explicit-quit path: control cancellation,
                        // local manager cache shutdown and the existing
                        // ExitRequested usage-export cancel/join.
                        core::request_exit(window.app_handle());
                        return;
                    }
                    if let Some(manager) = window.try_state::<usage_export::UsageExportManager>() {
                        let join = match manager.cancel_all_captured() {
                            Ok(join) => join,
                            Err(_) => {
                                eprintln!("failed to cancel hidden window usage export");
                                None
                            }
                        };
                        if let Some(join) = join {
                            tauri::async_runtime::spawn(async move {
                                let _ = join.wait().await;
                            });
                        }
                    }
                }
                if window.hide().is_err() {
                    eprintln!("failed to hide Sluice window");
                }
                #[cfg(debug_assertions)]
                if g0_probe::enabled() {
                    eprintln!(
                        "G0 CloseRequested prevented; hidden={:?}",
                        window.is_visible()
                    );
                }
            }
        });
    #[cfg(debug_assertions)]
    let handler: fn(tauri::ipc::Invoke<tauri::Wry>) -> bool = tauri::generate_handler![
        lifecycle_probe::lifecycle_probe,
        g0_probe::g0_probe_report,
        g1_probe::g1_probe,
        g2_probe::g2_probe,
        c3_probe::c3_probe,
        c4_probe::c4_probe,
        privacy_probe::privacy_probe,
        control::control_open,
        control::control_cancel,
        usage_export::usage_export_start,
        usage_export::usage_export_cancel,
        quota_auth::quota_auth_open,
        settings::settings_get,
        settings::settings_set,
        settings::settings_get_lightweight_mode,
        settings::settings_set_lightweight_mode,
        settings::settings_inspect,
        reminders::reminders_get,
        reminders::reminders_set,
        core::core_status,
        services::core_manage,
        services::service_logs,
        services::service_health,
        autostart::autostart_status,
        autostart::autostart_set,
        opencode::opencode_check,
        opencode::opencode_target,
        opencode::opencode_preview,
        opencode::opencode_write,
        opencode::editor::opencode_config_read,
        opencode::editor::opencode_config_peek,
        opencode::editor::opencode_config_preview,
        opencode::editor::opencode_config_write,
        opencode::quota::opencode_quota_read,
        opencode::quota::opencode_quota_disarm,
        opencode::quota::opencode_quota_remember,
        opencode::quota::opencode_quota_switch,
        opencode::managed::managed_status,
        opencode::managed::managed_preview,
        opencode::managed::managed_enable,
        opencode::managed::managed_undo_preview,
        opencode::managed::managed_undo,
        opencode::managed::managed_accounts_list,
        opencode::managed::managed_accounts_identify,
        opencode::managed::managed_scopes_list,
        opencode::managed::managed_scope_pair,
        opencode::managed::managed_scope_get,
        opencode::managed::managed_scope_select,
        opencode::managed::managed_scope_revoke,
        strict::strict_pair_scope,
        core::tools::core_migration_status,
        core::tools::core_migrate,
        core::tools::core_integrate,
        core::core_start,
        core::core_stop,
        core::core_log_tail,
        core::core_quit_cancel,
        core::core_quit_confirm,
        core::gui_quit,
        manager::manager_status,
        manager::manager_action,
        tray::tray_update,
        #[cfg(target_os = "macos")]
        update::updater_check,
        #[cfg(target_os = "macos")]
        update::updater_status,
        #[cfg(target_os = "macos")]
        update::updater_authorize,
        #[cfg(target_os = "macos")]
        update::updater_install,
    ];
    #[cfg(debug_assertions)]
    let builder = builder.invoke_handler(move |invoke| {
        if !privacy_probe::permit(
            invoke.message.webview_ref().app_handle(),
            invoke.message.command(),
        ) {
            invoke.resolver.reject("privacy_trial_command_refused");
            return true;
        }
        c4_probe::observe_command(
            invoke.message.webview_ref().app_handle(),
            invoke.message.command(),
        );
        handler(invoke)
    });
    #[cfg(not(debug_assertions))]
    let builder = builder.invoke_handler(tauri::generate_handler![
        control::control_open,
        control::control_cancel,
        usage_export::usage_export_start,
        usage_export::usage_export_cancel,
        quota_auth::quota_auth_open,
        settings::settings_get,
        settings::settings_set,
        settings::settings_get_lightweight_mode,
        settings::settings_set_lightweight_mode,
        settings::settings_inspect,
        reminders::reminders_get,
        reminders::reminders_set,
        core::core_status,
        services::core_manage,
        services::service_logs,
        services::service_health,
        autostart::autostart_status,
        autostart::autostart_set,
        opencode::opencode_check,
        opencode::opencode_target,
        opencode::opencode_preview,
        opencode::opencode_write,
        opencode::editor::opencode_config_read,
        opencode::editor::opencode_config_peek,
        opencode::editor::opencode_config_preview,
        opencode::editor::opencode_config_write,
        opencode::quota::opencode_quota_read,
        opencode::quota::opencode_quota_disarm,
        opencode::quota::opencode_quota_remember,
        opencode::quota::opencode_quota_switch,
        opencode::managed::managed_status,
        opencode::managed::managed_preview,
        opencode::managed::managed_enable,
        opencode::managed::managed_undo_preview,
        opencode::managed::managed_undo,
        opencode::managed::managed_accounts_list,
        opencode::managed::managed_accounts_identify,
        opencode::managed::managed_scopes_list,
        opencode::managed::managed_scope_pair,
        opencode::managed::managed_scope_get,
        opencode::managed::managed_scope_select,
        opencode::managed::managed_scope_revoke,
        strict::strict_pair_scope,
        core::tools::core_migration_status,
        core::tools::core_migrate,
        core::tools::core_integrate,
        core::core_start,
        core::core_stop,
        core::core_log_tail,
        core::core_quit_cancel,
        core::core_quit_confirm,
        core::gui_quit,
        manager::manager_status,
        manager::manager_action,
        tray::tray_update,
        #[cfg(target_os = "macos")]
        update::updater_check,
        #[cfg(target_os = "macos")]
        update::updater_status,
        #[cfg(target_os = "macos")]
        update::updater_authorize,
        #[cfg(target_os = "macos")]
        update::updater_install,
    ]);

    if std::env::args().any(|arg| arg == "--hidden") {
        for window in &mut context.config_mut().app.windows {
            if window.label == "main" {
                window.visible = false;
            }
        }
    }
    #[cfg(debug_assertions)]
    if std::env::var_os("GUI_C4_TRIAL_ROOT").is_some() {
        // Reject an incorrectly compiled trial before Tauri can create any WebView.
        c4_trial::window_config(context.config()).expect("c4_trial_window_invalid");
    }
    builder
        .build(context)
        .expect("failed to build Sluice GUI")
        .run(|app, event| match event {
            #[cfg(target_os = "macos")]
            RunEvent::Reopen { .. } => {
                if let Some(window) = app.get_webview_window("main") {
                    if window.show().and_then(|_| window.set_focus()).is_err() {
                        eprintln!("failed to reopen Sluice window");
                    }
                }
            }
            RunEvent::ExitRequested { api, .. } => {
                #[cfg(debug_assertions)]
                if g0_probe::enabled() {
                    eprintln!("G0 ExitRequested");
                }
                #[cfg(debug_assertions)]
                {
                    let _ = lifecycle_probe::observe_exit(lifecycle_probe::ExitEvent::Requested);
                }
                if let Some(manager) = app.try_state::<usage_export::UsageExportManager>() {
                    if manager.has_active() {
                        api.prevent_exit();
                        if manager.begin_exit_join() {
                            let join = manager.cancel_all_captured();
                            let handle = app.clone();
                            // Join off the AppKit main thread; the independent
                            // Core lifecycle remains local-only.
                            tauri::async_runtime::spawn(async move {
                                if let Ok(Some(join)) = join {
                                    let _ = join.wait().await;
                                }
                                handle.exit(0);
                            });
                        }
                    }
                }
                // Normal GUI exit is local only: no stop, cancel or child wait.
            }
            RunEvent::Exit => {
                #[cfg(debug_assertions)]
                if g0_probe::enabled() {
                    eprintln!("G0 Exit");
                }
                #[cfg(debug_assertions)]
                {
                    let _ = lifecycle_probe::observe_exit(lifecycle_probe::ExitEvent::Exited);
                }
                // A managed Core and the manager are independent processes.
            }
            _ => {}
        });
}

#[cfg(debug_assertions)]
fn setup_lifecycle_business(
    app: &tauri::AppHandle,
    guard: &lifecycle_probe::Guard,
) -> Result<(), error::Code> {
    guard.revalidate()?;
    app.manage(autostart::Fixture::default());
    app.manage(opencode::Plans::default());
    app.manage(opencode::managed::PlansState::default());
    app.manage(opencode::managed::AccountsState::default());
    let runtime = manager::Runtime::discover_fixture(guard.clone())?;
    let core = std::sync::Arc::new(core::CoreManager::from_runtime(runtime));
    let settings = std::sync::Arc::new(
        settings::SettingsStore::new(guard.home().into(), guard.config_dir(), core.clone())
            .with_executable(guard.gui())
            .with_lifecycle(Some(guard.clone())),
    );
    settings.get()?;
    let control = control::ControlClient::new(settings.clone())?;
    app.manage(settings);
    app.manage(control);
    app.manage(core.clone());
    core::monitor(&core, app.clone());
    tray::setup(app).map_err(|_| error::Code::Io)?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    /// The app menu replaces Tauri's default Edit menu, so it owns the standard
    /// responder selectors behind Cmd+C/V/X/A/Z. Native menu construction needs
    /// the process main thread, so guard the exact builder calls here instead.
    #[test]
    fn app_menu_keeps_native_edit_actions_and_custom_quit() {
        let production = include_str!("main.rs")
            .split_once("\n#[cfg(test)]")
            .expect("test module boundary")
            .0;
        let menu = production
            .split_once(".menu(|app| {")
            .expect("app menu closure")
            .1
            .split_once(".on_menu_event(")
            .expect("menu closure ends at the event handler")
            .0;
        let edit = menu
            .split_once("let edit = Submenu::with_items(")
            .expect("edit submenu")
            .1
            .split_once("Menu::with_items(")
            .expect("app menu items")
            .0;
        for (action, label) in [
            ("undo", "撤销"),
            ("redo", "重做"),
            ("cut", "剪切"),
            ("copy", "复制"),
            ("paste", "粘贴"),
            ("select_all", "全选"),
        ] {
            let item = format!("PredefinedMenuItem::{action}(app, Some(\"{label}\"))");
            assert!(
                edit.contains(&item),
                "edit submenu is missing native action {item}"
            );
        }
        let outer = menu
            .split_once("Menu::with_items(")
            .expect("app menu items")
            .1;
        assert!(
            outer.contains("&edit"),
            "app menu does not attach the edit submenu"
        );
        assert!(menu.contains("MenuItem::with_id(app, \"quit\""));
        assert!(menu.contains("\"CmdOrCtrl+Q\""));
    }

    #[test]
    fn lightweight_mode_close_quits_only_on_readable_true() {
        assert!(main_window_close_exits(Some(true)));
        assert!(!main_window_close_exits(Some(false)));
        assert!(!main_window_close_exits(None));
    }

    #[test]
    fn main_window_close_reads_the_local_setting_before_hiding() {
        let production = include_str!("main.rs")
            .split_once("\n#[cfg(test)]")
            .expect("test module boundary")
            .0;
        let close = production
            .split_once("WindowEvent::CloseRequested")
            .expect("main window close handler")
            .1
            .split_once("if window.hide()")
            .expect("hide fallback")
            .0;
        assert!(
            close.contains("lightweight_mode()"),
            "close must read the dedicated local preference, not manager IPC or shared settings"
        );
        assert!(!close.contains("selected_settings()"));
        assert!(close.contains("main_window_close_exits(lightweight_mode)"));
        assert!(close.contains("core::request_exit(window.app_handle())"));
    }

    #[test]
    fn lightweight_command_registration_and_acl_match() {
        let manifest = std::path::Path::new(env!("CARGO_MANIFEST_DIR"));
        let build = std::fs::read_to_string(manifest.join("build.rs")).unwrap();
        let main = std::fs::read_to_string(manifest.join("src/main.rs")).unwrap();
        let production = main
            .split_once("\n#[cfg(test)]")
            .expect("test module boundary")
            .0;
        let capability = std::fs::read_to_string(manifest.join("capabilities/main.json")).unwrap();
        for (command, permission, file) in [
            (
                "settings_get_lightweight_mode",
                "allow-settings-get-lightweight-mode",
                "settings_get_lightweight_mode.toml",
            ),
            (
                "settings_set_lightweight_mode",
                "allow-settings-set-lightweight-mode",
                "settings_set_lightweight_mode.toml",
            ),
        ] {
            assert_eq!(
                production.matches(command).count(),
                2,
                "{command} must be registered for debug and release"
            );
            assert_eq!(
                build.matches(command).count(),
                2,
                "both build command lists must generate {command}'s permission"
            );
            let permissions =
                std::fs::read_to_string(manifest.join("permissions/autogenerated").join(file))
                    .unwrap();
            assert!(permissions.contains(permission));
            assert!(permissions.contains(&permission.replace("allow-", "deny-")));
            assert!(permissions.contains(command));
        }
        assert!(capability.contains("allow-settings-get-lightweight-mode"));
        assert!(capability.contains("allow-settings-set-lightweight-mode"));
    }

    #[test]
    fn reminders_stay_native_and_the_webview_has_no_notification_acl() {
        let manifest = std::path::Path::new(env!("CARGO_MANIFEST_DIR"));
        let build = std::fs::read_to_string(manifest.join("build.rs")).unwrap();
        let main = std::fs::read_to_string(manifest.join("src/main.rs")).unwrap();
        let production = main
            .split_once("\n#[cfg(test)]")
            .expect("test module boundary")
            .0;
        for command in ["reminders_get", "reminders_set"] {
            assert_eq!(
                production.matches(command).count(),
                2,
                "{command} must be registered for debug and release"
            );
            assert_eq!(
                build.matches(command).count(),
                2,
                "both build command lists must generate {command}'s permission"
            );
            let permission = command.replace('_', "-");
            let generated = std::fs::read_to_string(
                manifest.join(format!("permissions/autogenerated/{command}.toml")),
            )
            .unwrap();
            assert!(generated.contains(&format!("allow-{permission}")));
            assert!(generated.contains(&format!("deny-{permission}")));
            assert!(generated.contains(command));
        }
        let capability: serde_json::Value = serde_json::from_str(
            &std::fs::read_to_string(manifest.join("capabilities/main.json")).unwrap(),
        )
        .unwrap();
        let permissions = capability["permissions"].as_array().unwrap();
        for permission in ["allow-reminders-get", "allow-reminders-set"] {
            assert!(
                permissions
                    .iter()
                    .any(|item| item.as_str() == Some(permission)),
                "capability is missing {permission}"
            );
        }
        assert!(
            !permissions.iter().any(|item| item
                .as_str()
                .is_some_and(|permission| permission.starts_with("notification:"))),
            "the webview must not directly request or schedule OS notifications"
        );
    }

    #[test]
    fn main_window_uses_the_overlay_titlebar_with_drag_and_double_click_permissions() {
        let manifest = std::path::Path::new(env!("CARGO_MANIFEST_DIR"));
        let config: serde_json::Value = serde_json::from_str(
            &std::fs::read_to_string(manifest.join("tauri.conf.json")).unwrap(),
        )
        .unwrap();
        let window = &config["app"]["windows"][0];
        assert_eq!(window["title"], "Sluice");
        assert_eq!(window["titleBarStyle"], "Overlay");
        assert_eq!(window["hiddenTitle"], true);
        assert_eq!(
            window["trafficLightPosition"],
            serde_json::json!({ "x": 16, "y": 24 })
        );

        let capability = std::fs::read_to_string(manifest.join("capabilities/main.json")).unwrap();
        for permission in [
            "core:window:allow-start-dragging",
            "core:window:allow-internal-toggle-maximize",
            "core:webview:allow-set-webview-zoom",
        ] {
            assert!(
                capability.contains(permission),
                "capability is missing {permission}"
            );
        }
        for prefix in ["fs:", "shell:", "dialog:"] {
            assert!(
                !capability.contains(prefix),
                "capability still grants a {prefix} permission"
            );
        }
    }
}
