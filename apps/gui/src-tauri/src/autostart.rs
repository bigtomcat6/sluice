use crate::error::Code;
use std::sync::Mutex;
use tauri::{AppHandle, Manager};
use tauri_plugin_autostart::ManagerExt;

#[derive(Default)]
pub struct Fixture(pub Mutex<bool>);
fn readback(
    change: Option<bool>,
    mut set: impl FnMut(bool) -> Result<(), Code>,
    get: impl FnOnce() -> Result<bool, Code>,
) -> Result<bool, Code> {
    if let Some(value) = change {
        set(value)?;
    }
    get()
}
fn operation(app: &AppHandle, change: Option<bool>) -> Result<bool, Code> {
    #[cfg(debug_assertions)]
    if crate::lifecycle_probe::requested()
        || app.try_state::<crate::lifecycle_probe::Guard>().is_some()
    {
        let guard = app
            .try_state::<crate::lifecycle_probe::Guard>()
            .ok_or(Code::SettingsInvalid)?;
        guard.revalidate()?;
        let fixture = app.state::<Fixture>();
        let mut value = fixture.0.lock().map_err(|_| Code::Io)?;
        if let Some(next) = change {
            *value = next;
        }
        return Ok(*value);
    }
    #[cfg(debug_assertions)]
    if std::env::var("MODELROUTER_AUTOSTART_TEST").as_deref() == Ok("1") {
        let fixture = app.state::<Fixture>();
        let mut value = fixture.0.lock().map_err(|_| Code::Io)?;
        if let Some(next) = change {
            *value = next
        }
        return Ok(*value);
    }
    let manager = app.autolaunch();
    readback(
        change,
        |enabled| {
            if enabled {
                manager.enable()
            } else {
                manager.disable()
            }
            .map_err(|_| Code::Io)
        },
        || manager.is_enabled().map_err(|_| Code::Io),
    )
}
#[tauri::command]
pub fn autostart_status(app: AppHandle) -> Result<bool, Code> {
    operation(&app, None)
}
#[tauri::command]
pub fn autostart_set(app: AppHandle, enabled: bool) -> Result<bool, Code> {
    operation(&app, Some(enabled))
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn plugin_readback_is_authority_not_requested_value() {
        assert_eq!(readback(Some(true), |_| Ok(()), || Ok(false)), Ok(false));
        assert_eq!(readback(Some(false), |_| Ok(()), || Ok(true)), Ok(true));
        assert_eq!(
            readback(
                Some(true),
                |_| Err(Code::Io),
                || panic!("must not conceal failure")
            ),
            Err(Code::Io)
        );
    }
}
