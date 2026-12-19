//! An admission spends one upstream attempt, independent of the bytes later relayed.
use serde::{Deserialize, Serialize};
use std::num::NonZeroU32;

const MINUTE_MS: u64 = 60_000;
const HOUR_MS: u64 = 60 * MINUTE_MS;
const HOURS_PER_DAY: u64 = 24;
const DAY_MS: u64 = HOURS_PER_DAY * HOUR_MS;
pub const DEVICE_ATTEMPTS: u32 = 20;

#[derive(Clone, Copy, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Limits {
    hourly: NonZeroU32,
    daily: NonZeroU32,
}

impl Default for Limits {
    fn default() -> Self {
        // At the 30-minute TTL, 600 attempts cover about 12 receivers for a full day.
        Self {
            hourly: NonZeroU32::new(120).unwrap(),
            daily: NonZeroU32::new(600).unwrap(),
        }
    }
}

#[derive(Clone, Copy, Default, Serialize, Deserialize)]
pub struct Usage {
    pub hourly: u32,
    pub daily: u32,
    hour: u64,
}

#[derive(Clone, Copy, Default, Serialize, Deserialize)]
pub struct DeviceWindow {
    pub expires_at: u64,
    attempts: u32,
}

#[derive(Debug)]
pub struct Exhausted {
    pub scope: &'static str,
    pub window_remaining_ms: u64,
}

impl Exhausted {
    // Owners can raise deployment limits mid-window. A rejected recheck
    // spends no capacity and never reaches the upstream issuer.
    pub const fn retry_ms(&self) -> u64 {
        if self.window_remaining_ms < MINUTE_MS {
            self.window_remaining_ms
        } else {
            MINUTE_MS
        }
    }
}

impl Usage {
    pub const fn at(self, now: u64) -> Self {
        let hour = now / HOUR_MS;
        Self {
            hourly: if hour == self.hour { self.hourly } else { 0 },
            daily: if hour / HOURS_PER_DAY == self.hour / HOURS_PER_DAY {
                self.daily
            } else {
                0
            },
            hour,
        }
    }

    pub const fn reserve(
        self,
        limits: Limits,
        mut device: DeviceWindow,
        now: u64,
    ) -> Result<(Self, DeviceWindow), Exhausted> {
        let mut usage = self.at(now);
        if device.expires_at <= now {
            device = DeviceWindow {
                attempts: 0,
                expires_at: now.saturating_add(MINUTE_MS),
            };
        }
        if usage.daily >= limits.daily.get() {
            return Err(Exhausted {
                scope: "deployment_day",
                window_remaining_ms: DAY_MS - now % DAY_MS,
            });
        }
        if usage.hourly >= limits.hourly.get() {
            return Err(Exhausted {
                scope: "deployment_hour",
                window_remaining_ms: HOUR_MS - now % HOUR_MS,
            });
        }
        if device.attempts >= DEVICE_ATTEMPTS {
            return Err(Exhausted {
                scope: "device",
                window_remaining_ms: device.expires_at - now,
            });
        }
        usage.daily += 1;
        usage.hourly += 1;
        device.attempts += 1;
        Ok((usage, device))
    }
}

#[cfg(test)]
#[path = "turn_budget_tests.rs"]
mod tests;
