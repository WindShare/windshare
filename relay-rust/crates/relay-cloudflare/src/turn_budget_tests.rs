use super::*;
use serde_json::json;

fn limits(hourly: u32, daily: u32) -> Limits {
    serde_json::from_value(json!({"hourly": hourly, "daily": daily})).unwrap()
}

#[test]
fn deployment_windows_survive_reloads_and_expire_at_utc_boundaries() {
    let now = DAY_MS - HOUR_MS - 1;
    let limits = limits(1, 2);
    let (usage, _) = Usage::default()
        .reserve(limits, DeviceWindow::default(), now)
        .unwrap();
    let restored: Usage = serde_json::from_value(json!(usage)).unwrap();
    let Err(hour) = restored.reserve(limits, DeviceWindow::default(), now) else {
        panic!()
    };
    assert_eq!((hour.scope, hour.retry_ms()), ("deployment_hour", 1));
    let (usage, _) = restored
        .reserve(limits, DeviceWindow::default(), now + 1)
        .unwrap();
    assert_eq!((usage.hourly, usage.daily), (1, 2));
    let Err(day) = usage.reserve(limits, DeviceWindow::default(), now + 1) else {
        panic!()
    };
    assert_eq!((day.scope, day.retry_ms()), ("deployment_day", MINUTE_MS));
    assert_eq!(day.window_remaining_ms, HOUR_MS);
    let (usage, _) = usage
        .reserve(limits, DeviceWindow::default(), DAY_MS)
        .unwrap();
    assert_eq!((usage.hourly, usage.daily), (1, 1));
}

#[test]
fn device_window_survives_midnight_and_rejections_do_not_spend_deployment_budget() {
    let mut usage = Usage::default();
    let mut device = DeviceWindow::default();
    let limits = Limits::default();
    let start = DAY_MS - 1;
    for _ in 0..DEVICE_ATTEMPTS {
        (usage, device) = usage.reserve(limits, device, start).unwrap();
    }
    let restored = serde_json::from_value(json!(device)).unwrap();
    let Err(blocked) = usage.reserve(limits, restored, DAY_MS) else {
        panic!()
    };
    assert_eq!(
        (blocked.scope, blocked.retry_ms()),
        ("device", MINUTE_MS - 1)
    );
    let (usage, _) = usage
        .reserve(limits, DeviceWindow::default(), DAY_MS)
        .unwrap();
    let (usage, device) = usage.reserve(limits, restored, start + MINUTE_MS).unwrap();
    assert_eq!((usage.daily, device.attempts), (2, 1));
}
