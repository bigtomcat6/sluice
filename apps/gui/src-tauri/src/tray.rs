use crate::error::Code;
use serde::{Deserialize, Serialize};
use std::{
    collections::{HashMap, HashSet},
    sync::Mutex,
};
use tauri::{
    menu::{CheckMenuItem, Menu, MenuItem, Submenu},
    tray::TrayIconBuilder,
    Emitter, Manager,
};

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Model {
    title: String,
    connection: String,
    core: String,
    can_start: bool,
    can_stop: bool,
    #[serde(default)]
    can_restart: bool,
    #[serde(default)]
    notice: Option<String>,
    endpoints: Vec<Endpoint>,
}
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
struct Endpoint {
    id: String,
    model: String,
    #[serde(default)]
    group: Option<String>,
    accounts: Vec<Account>,
}
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
struct Account {
    id: String,
    current: bool,
    enabled: bool,
    #[serde(default)]
    pinned: bool,
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct AccountRow {
    id: String,
    label: String,
    enabled: bool,
    current: bool,
}

/// One account row in the received order. Labels are native menu text only;
/// the TS side owns plan-then-others ordering.
fn account_rows(endpoint: &Endpoint) -> Vec<AccountRow> {
    endpoint
        .accounts
        .iter()
        .map(|account| AccountRow {
            id: format!("tray/select/{}/{}", endpoint.id, account.id),
            label: if account.pinned {
                format!("{}（置顶）", account.id)
            } else {
                account.id.clone()
            },
            enabled: account.enabled && (!account.current || endpoint.group.is_some()),
            current: account.current,
        })
        .collect()
}

/// The single restore action appears only for a route that has a pin.
fn restore_row(endpoint: &Endpoint) -> Option<(String, String)> {
    endpoint
        .accounts
        .iter()
        .any(|account| account.pinned)
        .then(|| {
            (
                format!("tray/unpin/{}", endpoint.id),
                "恢复名单顺序".to_owned(),
            )
        })
}
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
enum Action {
    Select { endpoint: String, account: String },
    Unpin { endpoint: String },
    Start,
    Stop,
    Restart,
    Open,
    Quit,
}
impl Model {
    fn validate(&self) -> Result<(), Code> {
        if !display_safe(&self.title, 20)
            || !display_safe(&self.connection, 128)
            || !display_safe(&self.core, 128)
            || self.endpoints.len() > 16
            || self
                .notice
                .as_deref()
                .is_some_and(|notice| !display_safe(notice, 128))
        {
            return Err(Code::SettingsInvalid);
        }
        let mut endpoints = HashSet::new();
        for endpoint in &self.endpoints {
            if !crate::control::slug(&endpoint.id)
                || !crate::control::slug(&endpoint.model)
                || endpoint
                    .group
                    .as_deref()
                    .is_some_and(|group| !crate::control::slug(group))
                || !endpoints.insert(&endpoint.id)
                || endpoint.accounts.len() > 32
            {
                return Err(Code::SettingsInvalid);
            }
            let mut accounts = HashSet::new();
            if endpoint.accounts.iter().filter(|a| a.current).count() > 1
                || endpoint.accounts.iter().filter(|a| a.pinned).count() > 1
            {
                return Err(Code::SettingsInvalid);
            }
            for account in &endpoint.accounts {
                if !crate::control::slug(&account.id)
                    || !accounts.insert(&account.id)
                    || (account.current && account.enabled && endpoint.group.is_none())
                {
                    return Err(Code::SettingsInvalid);
                }
            }
        }
        Ok(())
    }
    fn action(&self, id: &str) -> Option<Action> {
        match id {
            "tray/open" => return Some(Action::Open),
            "tray/quit" => return Some(Action::Quit),
            "tray/start" if self.can_start => return Some(Action::Start),
            "tray/stop" if self.can_stop => return Some(Action::Stop),
            "tray/restart" if self.can_restart => return Some(Action::Restart),
            _ => {}
        }
        if let Some(endpoint) = id.strip_prefix("tray/unpin/") {
            let found = self.endpoints.iter().find(|e| e.id == endpoint)?;
            return found
                .accounts
                .iter()
                .any(|account| account.pinned)
                .then(|| Action::Unpin {
                    endpoint: endpoint.into(),
                });
        }
        let choice = id.strip_prefix("tray/select/")?;
        let (endpoint, account) = choice.split_once('/')?;
        let found = self.endpoints.iter().find(|e| e.id == endpoint)?;
        found
            .accounts
            .iter()
            .find(|a| a.id == account && a.enabled && (!a.current || found.group.is_some()))
            .map(|_| Action::Select {
                endpoint: endpoint.into(),
                account: account.into(),
            })
    }
}
// Reject, rather than interpret, unsafe display input at the IPC boundary.
fn display_safe(value: &str, max: usize) -> bool {
    value.len() <= max * 4 && value.chars().count() <= max && value.chars().all(|c| {
        !c.is_control() && !matches!(c as u32, 0x200b..=0x200f | 0x2028..=0x202e | 0x2060..=0x206f | 0xfff9..=0xfffb | 0x1d173..=0x1d17a | 0xe0001 | 0xe0020..=0xe007f | 0xfeff)
    })
}
#[derive(Default)]
struct Publisher {
    model: Option<Model>,
}
impl Publisher {
    fn action(
        &self,
        id: &str,
        mut restore: impl FnMut(&str, bool) -> Result<(), Code>,
    ) -> Result<Option<Action>, Code> {
        let Some(model) = &self.model else {
            return Ok(None);
        };
        // muda auto-toggles before the event; only the published snapshot owns checked state.
        let mut restored = Ok(());
        for endpoint in &model.endpoints {
            for account in &endpoint.accounts {
                if restore(
                    &format!("tray/select/{}/{}", endpoint.id, account.id),
                    account.current,
                )
                .is_err()
                {
                    restored = Err(Code::Io);
                }
            }
        }
        restored?;
        Ok(model.action(id))
    }

    fn update(
        &mut self,
        model: Model,
        publish: impl FnOnce(&Model) -> Result<(), Code>,
    ) -> Result<bool, Code> {
        model.validate()?;
        if self.model.as_ref() == Some(&model) {
            return Ok(false);
        }
        publish(&model)?;
        self.model = Some(model);
        Ok(true)
    }
}

type AccountItems = HashMap<String, CheckMenuItem<tauri::Wry>>;

struct NativeTray {
    publisher: Publisher,
    accounts: AccountItems,
    #[cfg(debug_assertions)]
    probe_menu: Menu<tauri::Wry>,
}

pub struct TrayState(Mutex<NativeTray>);

fn menu(app: &tauri::AppHandle, model: &Model) -> tauri::Result<(Menu<tauri::Wry>, AccountItems)> {
    let menu = Menu::new(app)?;
    let mut accounts = HashMap::new();
    // Escape native mnemonic syntax; all control/format characters were rejected above.
    for text in [
        format!("连接：{}", model.connection),
        format!("Core：{}", model.core),
    ] {
        menu.append(&MenuItem::new(
            app,
            text.replace('&', "&&"),
            false,
            None::<&str>,
        )?)?;
    }
    if let Some(notice) = &model.notice {
        menu.append(&MenuItem::new(
            app,
            format!("提示：{notice}").replace('&', "&&"),
            false,
            None::<&str>,
        )?)?;
    }
    for endpoint in &model.endpoints {
        let submenu = Submenu::new(app, format!("{} · {}", endpoint.id, endpoint.model), true)?;
        for row in account_rows(endpoint) {
            let item = CheckMenuItem::with_id(
                app,
                &row.id,
                &row.label,
                row.enabled,
                row.current,
                None::<&str>,
            )?;
            submenu.append(&item)?;
            accounts.insert(row.id, item);
        }
        if let Some((id, text)) = restore_row(endpoint) {
            submenu.append(&MenuItem::with_id(app, id, text, true, None::<&str>)?)?;
        }
        menu.append(&submenu)?;
    }
    for (id, text, enabled) in [
        ("tray/start", "启动 Core", model.can_start),
        ("tray/stop", "停止 Core…", model.can_stop),
        ("tray/restart", "重启 Core", model.can_restart),
        ("tray/open", "打开主窗口", true),
        ("tray/quit", "退出 Sluice", true),
    ] {
        menu.append(&MenuItem::with_id(app, id, text, enabled, None::<&str>)?)?;
    }
    Ok((menu, accounts))
}

pub fn setup(app: &tauri::AppHandle) -> tauri::Result<()> {
    let initial = Model {
        title: "—".into(),
        connection: "连接中".into(),
        core: "Core 状态读取中…".into(),
        can_start: false,
        can_stop: false,
        can_restart: false,
        notice: None,
        endpoints: vec![],
    };
    let (menu, accounts) = menu(app, &initial)?;
    let mut builder = TrayIconBuilder::with_id("sluice")
        .title(&initial.title)
        .menu(&menu)
        .icon_as_template(true)
        .on_menu_event(|app, event| {
            let action = app.state::<TrayState>().0.lock().ok().and_then(|p| {
                #[cfg(debug_assertions)]
                let probe = crate::g2_probe::mode(app).is_some()
                    && matches!(
                        event.id().as_ref(),
                        "tray/select/lab/go-a" | "tray/select/lab/go-b"
                    );
                #[cfg(debug_assertions)]
                if probe {
                    crate::g2_probe::report(
                        crate::g2_probe::Step::NativeFlip,
                        p.accounts
                            .get(event.id().as_ref())
                            .is_some_and(|item| item.is_checked().unwrap_or(false)),
                    );
                }
                let action = p
                    .publisher
                    .action(event.id().as_ref(), |id, checked| {
                        p.accounts
                            .get(id)
                            .ok_or(Code::Io)?
                            .set_checked(checked)
                            .map_err(|_| Code::Io)
                    })
                    .ok()
                    .flatten();
                #[cfg(debug_assertions)]
                if probe {
                    crate::g2_probe::report(
                        crate::g2_probe::Step::FlipRestored,
                        p.publisher.model.as_ref().is_some_and(|model| {
                            model.endpoints.iter().all(|endpoint| {
                                endpoint.accounts.iter().all(|account| {
                                    p.accounts
                                        .get(&format!("tray/select/{}/{}", endpoint.id, account.id))
                                        .is_some_and(|item| {
                                            item.is_checked().ok() == Some(account.current)
                                        })
                                })
                            })
                        }),
                    );
                }
                action
            });
            let Some(action) = action else {
                return;
            };
            if action == Action::Quit {
                crate::core::request_exit(app);
                return;
            }
            let Some(window) = app.get_webview_window("main") else {
                return;
            };
            if window.show().and_then(|_| window.set_focus()).is_err() {
                return;
            }
            if action != Action::Open {
                #[cfg(debug_assertions)]
                crate::g2_probe::report(
                    crate::g2_probe::Step::ActionFocused,
                    window.is_visible().unwrap_or(false) && window.is_focused().unwrap_or(false),
                );
                let _ = app.emit_to("main", "tray-action", action);
            }
        });
    if let Some(icon) = app.default_window_icon() {
        builder = builder.icon(icon.clone());
    }
    builder.build(app)?;
    app.manage(TrayState(Mutex::new(NativeTray {
        publisher: Publisher {
            model: Some(initial),
        },
        accounts,
        #[cfg(debug_assertions)]
        probe_menu: menu,
    })));
    Ok(())
}

#[tauri::command]
pub fn tray_update(
    app: tauri::AppHandle,
    state: tauri::State<'_, TrayState>,
    model: Model,
) -> Result<(), Code> {
    // This synchronous command executes on the main thread, as do native menu callbacks.
    let mut state = state.0.lock().map_err(|_| Code::Io)?;
    let NativeTray {
        publisher,
        accounts,
        #[cfg(debug_assertions)]
        probe_menu,
    } = &mut *state;
    publisher.update(model, |model| {
        let tray = app.tray_by_id("sluice").ok_or(Code::Io)?;
        let (menu, new_accounts) = menu(&app, model).map_err(|_| Code::Io)?;
        tray.set_title(Some(&model.title)).map_err(|_| Code::Io)?;
        #[cfg(debug_assertions)]
        let kept_menu = menu.clone();
        tray.set_menu(Some(menu)).map_err(|_| Code::Io)?;
        #[cfg(debug_assertions)]
        {
            *probe_menu = kept_menu;
        }
        *accounts = new_accounts;
        Ok(())
    })?;
    drop(state);
    #[cfg(debug_assertions)]
    crate::g2_probe::observe_title(&app);
    Ok(())
}

#[cfg(debug_assertions)]
pub fn probe_checks(app: &tauri::AppHandle) -> Result<(bool, bool, bool, bool), &'static str> {
    let state = app.state::<TrayState>();
    let state = state.0.lock().map_err(|_| "io")?;
    let checked = |id| {
        state
            .accounts
            .get(id)
            .map(|a| a.is_checked().unwrap_or(false))
            .unwrap_or(false)
    };
    let items = state.probe_menu.items().map_err(|_| "io")?;
    let enabled = |id: &str| {
        items
            .iter()
            .find(|i| i.id().as_ref() == id)
            .and_then(|i| i.as_menuitem())
            .is_some_and(|i| i.is_enabled().unwrap_or(false))
    };
    Ok((
        checked("tray/select/lab/go-a"),
        checked("tray/select/lab/go-b"),
        enabled("tray/start"),
        enabled("tray/stop"),
    ))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::{cell::Cell, collections::HashMap};
    fn model() -> Model {
        serde_json::from_value(serde_json::json!({ "title": "a", "connection": "已连接", "core": "运行中（外部启动）", "can_start": false, "can_stop": false,
            "endpoints": [{ "id": "main", "model": "m", "accounts": [{ "id": "a", "current": true, "enabled": false }, { "id": "b", "current": false, "enabled": true }] }] })).unwrap()
    }
    #[test]
    fn native_flip_is_restored_before_unhandled_or_failed_action_and_identical_update() {
        for outcome in ["unhandled", "show_failed", "focus_failed", "emit_failed"] {
            let mut p = Publisher::default();
            p.update(model(), |_| Ok(())).unwrap();
            let checks = HashMap::from([
                ("tray/select/main/a", Cell::new(true)),
                ("tray/select/main/b", Cell::new(false)),
            ]);
            // muda toggles B before delivering the native menu event.
            checks["tray/select/main/b"].set(true);
            let result = p
                .action("tray/select/main/b", |id, checked| {
                    checks[id].set(checked);
                    Ok(())
                })
                .and_then(|action| {
                    assert!(matches!(action, Some(Action::Select { .. })));
                    assert!(checks["tray/select/main/a"].get(), "{outcome}");
                    assert!(!checks["tray/select/main/b"].get(), "{outcome}");
                    // No JS listener, or an error after native restoration: no new projection.
                    if outcome == "unhandled" {
                        Ok(())
                    } else {
                        Err(Code::Io)
                    }
                });
            assert_eq!(result.is_ok(), outcome == "unhandled");
            assert_eq!(
                p.update(model(), |_| panic!("identical model must not rebuild")),
                Ok(false)
            );
            assert!(checks["tray/select/main/a"].get());
            assert!(!checks["tray/select/main/b"].get());
        }
    }

    #[test]
    fn native_flip_is_restored_even_for_current_disabled_or_unknown_actions() {
        let mut m = model();
        m.endpoints[0].accounts[1].enabled = false;
        let mut p = Publisher::default();
        p.update(m.clone(), |_| Ok(())).unwrap();
        for id in ["tray/select/main/a", "tray/select/main/b", "unknown"] {
            let checks = HashMap::from([
                ("tray/select/main/a", Cell::new(false)),
                ("tray/select/main/b", Cell::new(true)),
            ]);
            assert_eq!(
                p.action(id, |id, checked| {
                    checks[id].set(checked);
                    Ok(())
                }),
                Ok(None)
            );
            assert_eq!(
                p.update(m.clone(), |_| panic!("identical model must not rebuild")),
                Ok(false)
            );
            assert!(checks["tray/select/main/a"].get(), "{id}");
            assert!(!checks["tray/select/main/b"].get(), "{id}");
        }
    }

    #[test]
    fn restore_failure_does_not_authorize_action_and_restores_remaining_accounts() {
        let mut p = Publisher::default();
        p.update(model(), |_| Ok(())).unwrap();
        let b = Cell::new(true);
        assert_eq!(
            p.action("tray/select/main/b", |id, checked| {
                if id == "tray/select/main/a" {
                    Err(Code::Io)
                } else {
                    b.set(checked);
                    Ok(())
                }
            }),
            Err(Code::Io)
        );
        assert!(!b.get());
    }

    #[test]
    fn target_group_current_provider_is_an_explicit_exit_action_and_notice_is_bounded() {
        let raw = serde_json::json!({
            "title": "a", "connection": "ok", "core": "running", "can_start": false, "can_stop": false,
            "notice": "配置已保存，已退出目标组；选择未完成",
            "endpoints": [{ "id": "main", "model": "m", "group": "auto", "accounts": [
                { "id": "a", "current": true, "enabled": true },
                { "id": "b", "current": false, "enabled": true }
            ] }]
        });
        let m: Model = serde_json::from_value(raw).unwrap();
        assert_eq!(m.validate(), Ok(()));
        assert_eq!(
            m.action("tray/select/main/a"),
            Some(Action::Select {
                endpoint: "main".into(),
                account: "a".into()
            })
        );
        let mut bad = m.clone();
        bad.endpoints[0].group = Some("../bad".into());
        assert_eq!(bad.validate(), Err(Code::SettingsInvalid));
        let mut bad = m;
        bad.notice = Some("x".repeat(129));
        assert_eq!(bad.validate(), Err(Code::SettingsInvalid));
    }

    #[test]
    fn empty_library_and_unassigned_link_publish_without_authorizing_cached_choices() {
        for with_link in [false, true] {
            let mut m = model();
            m.title = "—".into();
            if with_link {
                m.endpoints[0].accounts.clear();
            } else {
                m.endpoints.clear();
            }
            let mut publisher = Publisher::default();
            assert_eq!(publisher.update(m, |_| Ok(())), Ok(true));
            assert_eq!(
                publisher.action("tray/select/main/b", |_, _| panic!("no account to restore")),
                Ok(None)
            );
            assert_eq!(
                publisher.action("tray/open", |_, _| Ok(())),
                Ok(Some(Action::Open))
            );
            assert_eq!(
                publisher.action("tray/quit", |_, _| Ok(())),
                Ok(Some(Action::Quit))
            );
        }
    }

    #[test]
    fn c3_tray_requires_current_model_and_bounds_it_as_a_slug() {
        let raw = r#"{"title":"a","connection":"ok","core":"running","can_start":false,"can_stop":false,"endpoints":[{"id":"build","model":"m._-1","accounts":[]}]}"#;
        let m: Model = serde_json::from_str(raw).expect("model is required in the tray projection");
        assert_eq!(m.validate(), Ok(()));
        for bad in ["", "../m", "m\n", "A", &"a".repeat(65)] {
            let value = raw.replace("m._-1", bad);
            assert!(!serde_json::from_str::<Model>(&value).is_ok_and(|m| m.validate().is_ok()));
        }
        assert!(serde_json::from_str::<Model>(&raw.replace(r#""model":"m._-1","#, "")).is_err());
    }

    #[test]
    fn validates_slug_counts_duplicates_and_current_invariants() {
        assert_eq!(model().validate(), Ok(()));
        for slug in ["", "../x", "A", "a/b", "a?token=x", &"a".repeat(65)] {
            let mut m = model();
            m.endpoints[0].id = slug.into();
            assert!(m.validate().is_err(), "{slug}");
            let mut m = model();
            m.endpoints[0].accounts[0].id = slug.into();
            assert!(m.validate().is_err(), "{slug}");
        }
        let mut m = model();
        m.endpoints.push(m.endpoints[0].clone());
        assert!(m.validate().is_err());
        let mut m = model();
        let duplicate = m.endpoints[0].accounts[0].clone();
        m.endpoints[0].accounts.push(duplicate);
        assert!(m.validate().is_err());
        let mut m = model();
        m.endpoints[0].accounts[1].current = true;
        assert!(m.validate().is_err());
        let mut m = model();
        m.endpoints[0].accounts[0].enabled = true;
        assert!(m.validate().is_err());
        let mut m = model();
        m.endpoints = (0..16)
            .map(|i| Endpoint {
                id: format!("e{i}"),
                model: "m".into(),
                group: None,
                accounts: (0..32)
                    .map(|j| Account {
                        id: format!("a{j}"),
                        current: j == 0,
                        enabled: j != 0,
                        pinned: false,
                    })
                    .collect(),
            })
            .collect();
        assert_eq!(m.validate(), Ok(()));
        m.endpoints[0].accounts.push(Account {
            id: "overflow".into(),
            current: false,
            enabled: true,
            pinned: false,
        });
        assert!(m.validate().is_err());
        m.endpoints[0].accounts.pop();
        m.endpoints.push(Endpoint {
            id: "overflow".into(),
            model: "m".into(),
            group: None,
            accounts: vec![],
        });
        assert!(m.validate().is_err());
    }
    #[test]
    fn rejects_unbounded_unsafe_display_and_unknown_or_duplicate_fields() {
        for text in ["x\n", "x\u{1b}[31m", "x\u{200b}", "x\u{202e}", "x\u{feff}"] {
            let mut m = model();
            m.connection = text.into();
            assert!(m.validate().is_err());
        }
        let mut m = model();
        m.title = "a".repeat(21);
        assert!(m.validate().is_err());
        let mut m = model();
        m.core = "a".repeat(129);
        assert!(m.validate().is_err());
        let raw = r#"{"title":"—","connection":"已断开","core":"未运行","can_start":false,"can_stop":false,"endpoints":[]}"#;
        assert!(serde_json::from_str::<Model>(&format!(
            "{},\"token\":\"secret\"}}",
            &raw[..raw.len() - 1]
        ))
        .is_err());
        assert!(serde_json::from_str::<Model>(&format!(
            "{},\"title\":\"x\"}}",
            &raw[..raw.len() - 1]
        ))
        .is_err());
        let raw = raw.replace("[]", r#"[{"id":"main","accounts":[],"url":"http://bad"}]"#);
        assert!(serde_json::from_str::<Model>(&raw).is_err());
    }
    #[test]
    fn identical_model_does_not_publish_changes_do_and_failed_publish_is_retryable() {
        let mut p = Publisher::default();
        let mut count = 0;
        assert_eq!(
            p.update(model(), |_| {
                count += 1;
                Ok(())
            }),
            Ok(true)
        );
        assert_eq!(
            p.update(model(), |_| {
                count += 1;
                Ok(())
            }),
            Ok(false)
        );
        assert_eq!(count, 1);
        let mut changed = model();
        changed.connection = "数据陈旧".into();
        assert_eq!(p.update(changed.clone(), |_| Err(Code::Io)), Err(Code::Io));
        assert_eq!(p.model, Some(model()));
        assert_eq!(
            p.update(changed.clone(), |_| {
                count += 1;
                Ok(())
            }),
            Ok(true)
        );
        assert_eq!(p.model, Some(changed));
        assert_eq!(count, 2);
        let mut invalid = model();
        invalid.endpoints[0].id = "../bad".into();
        assert!(p
            .update(invalid, |_| {
                count += 1;
                Ok(())
            })
            .is_err());
        assert_eq!(count, 2);
    }
    #[test]
    fn menu_keeps_given_order() {
        let m: Model = serde_json::from_value(serde_json::json!({
            "title": "a", "connection": "ok", "core": "running", "can_start": false, "can_stop": false,
            "endpoints": [{ "id": "main", "model": "m", "accounts": [
                { "id": "c", "current": true, "enabled": false },
                { "id": "a", "current": false, "enabled": true },
                { "id": "b", "current": false, "enabled": true }
            ] }]
        }))
        .unwrap();
        assert_eq!(m.validate(), Ok(()));
        let rows = account_rows(&m.endpoints[0]);
        assert_eq!(
            rows.iter().map(|row| row.id.as_str()).collect::<Vec<_>>(),
            [
                "tray/select/main/c",
                "tray/select/main/a",
                "tray/select/main/b"
            ]
        );
        assert!(rows[0].current);
        assert!(!rows[1].current);
        assert!(!rows.iter().any(|row| row.id.contains("unpin")));
    }

    #[test]
    fn pinned_route_offers_restore() {
        let mut m = model();
        m.endpoints[0].accounts[1].pinned = true;
        assert_eq!(m.validate(), Ok(()));
        let endpoint = &m.endpoints[0];
        assert_eq!(
            restore_row(endpoint),
            Some(("tray/unpin/main".into(), "恢复名单顺序".into()))
        );
        let rows = account_rows(endpoint);
        assert_eq!(rows[1].id, "tray/select/main/b");
        assert_eq!(rows[1].label, "b（置顶）");
        assert!(!rows[1].label.contains('&'));
        let mut unpinned = model();
        unpinned.endpoints[0].accounts[1].pinned = false;
        assert_eq!(restore_row(&unpinned.endpoints[0]), None);
    }

    #[test]
    fn restore_action_unpins() {
        let mut m = model();
        m.endpoints[0].accounts[1].pinned = true;
        let action = m.action("tray/unpin/main");
        assert_eq!(
            action,
            Some(Action::Unpin {
                endpoint: "main".into()
            })
        );
        assert_eq!(
            serde_json::to_value(action.unwrap()).unwrap(),
            serde_json::json!({"kind":"unpin","endpoint":"main"})
        );
        for id in ["tray/unpin/other", "tray/unpin/main/extra", "tray/unpin/"] {
            assert_eq!(m.action(id), None, "{id}");
        }
        assert_eq!(
            m.action("tray/select/main/b"),
            Some(Action::Select {
                endpoint: "main".into(),
                account: "b".into()
            })
        );
        let mut unpinned = model();
        unpinned.endpoints[0].accounts[1].pinned = false;
        assert_eq!(unpinned.action("tray/unpin/main"), None);
    }

    #[test]
    fn rejects_multiple_pinned_accounts_per_route() {
        let mut m = model();
        m.endpoints[0].accounts[0].pinned = true;
        m.endpoints[0].accounts[1].pinned = true;
        assert_eq!(m.validate(), Err(Code::SettingsInvalid));
        m.endpoints[0].accounts[1].pinned = false;
        assert_eq!(m.validate(), Ok(()));
        m.endpoints.push(Endpoint {
            id: "second".into(),
            model: "m".into(),
            group: None,
            accounts: vec![Account {
                id: "a".into(),
                current: false,
                enabled: true,
                pinned: true,
            }],
        });
        assert_eq!(m.validate(), Ok(()));
    }

    #[test]
    fn fixed_actions_never_authorize_commands_urls_current_or_disabled_accounts() {
        let mut m = model();
        assert_eq!(
            m.action("tray/select/main/b"),
            Some(Action::Select {
                endpoint: "main".into(),
                account: "b".into()
            })
        );
        assert_eq!(m.action("tray/open"), Some(Action::Open));
        assert_eq!(m.action("tray/quit"), Some(Action::Quit));
        for id in [
            "tray/select/main/a",
            "tray/select/main/missing",
            "tray/select/other/b",
            "tray/select/../b",
            "tray/start",
            "tray/stop",
            "core_stop",
            "http://bad",
            "tray/select/main/b/extra",
        ] {
            assert_eq!(m.action(id), None, "{id}");
        }
        m.can_start = true;
        assert_eq!(m.action("tray/start"), Some(Action::Start));
        m.can_stop = true;
        assert_eq!(m.action("tray/stop"), Some(Action::Stop));
        m.endpoints[0].accounts[1].enabled = false;
        assert_eq!(m.action("tray/select/main/b"), None);
    }
}
