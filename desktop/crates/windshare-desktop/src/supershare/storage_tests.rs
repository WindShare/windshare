use super::Storage;
use crate::supershare::{
    payments::{Coin, Payment},
    state::{Activation, Entitlement, ExpirationCheck, MONTH_DURATION, Plan, State},
};
use std::{
    cell::RefCell,
    fs, io,
    path::PathBuf,
    sync::Once,
    time::{Duration, UNIX_EPOCH},
};
use tracing_subscriber::fmt::MakeWriter;
use windshare_activation::InstallChannel;

thread_local! {
    static CAPTURED_LOGS: RefCell<Option<Vec<u8>>> = const { RefCell::new(None) };
}

#[derive(Clone, Copy)]
struct ThreadLocalLogWriter;

impl io::Write for ThreadLocalLogWriter {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        CAPTURED_LOGS.with(|slot| {
            if let Some(buffer) = slot.borrow_mut().as_mut() {
                buffer.extend_from_slice(buf);
            }
        });
        Ok(buf.len())
    }

    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

impl<'a> MakeWriter<'a> for ThreadLocalLogWriter {
    type Writer = Self;

    fn make_writer(&'a self) -> Self::Writer {
        *self
    }
}

struct CaptureGuard;

impl Drop for CaptureGuard {
    fn drop(&mut self) {
        CAPTURED_LOGS.with(|slot| {
            *slot.borrow_mut() = None;
        });
    }
}

fn capture_logs(run: impl FnOnce()) -> String {
    // Install one process-wide subscriber so concurrent test threads cannot cache
    // `Interest::never()` on storage callsites via `NoSubscriber` or race `with_default`.
    static INSTALL: Once = Once::new();
    INSTALL.call_once(|| {
        let subscriber = tracing_subscriber::fmt()
            .with_writer(ThreadLocalLogWriter)
            .with_ansi(false)
            .with_max_level(tracing::Level::TRACE)
            .finish();
        let _ = tracing::subscriber::set_global_default(subscriber);
    });
    tracing::callsite::rebuild_interest_cache();
    CAPTURED_LOGS.with(|slot| {
        *slot.borrow_mut() = Some(Vec::new());
    });
    let _guard = CaptureGuard;
    run();
    let bytes = CAPTURED_LOGS.with(|slot| slot.borrow_mut().take().unwrap_or_default());
    String::from_utf8(bytes).unwrap()
}

#[test]
fn long_term_activation_round_trips_every_payment_method() {
    let temp = tempfile::tempdir().unwrap();
    let storage = Storage::at(temp.path().join("supershare"));
    let now = UNIX_EPOCH + Duration::from_hours(500_000);

    let mut methods = vec![Payment::Alipay, Payment::WeChat, Payment::Kofi];
    methods.extend(Coin::ALL.into_iter().map(Payment::Crypto));

    for payment in methods {
        let saved = Activation::new(Plan::LongTerm, payment, now);
        storage.save(saved);
        assert_eq!(storage.load(now + MONTH_DURATION * 24), Some(saved));
    }
}

#[test]
fn month_activation_expires_locally_and_clears_file() {
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join("supershare");
    let storage = Storage::at(path.clone());
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let saved = Activation::new(Plan::Month, Payment::Alipay, start);
    storage.save(saved);

    assert_eq!(
        storage.load(start + MONTH_DURATION - Duration::from_secs(1)),
        Some(saved)
    );
    assert_eq!(storage.load(start + MONTH_DURATION), None);
    assert!(!path.exists());
}

#[test]
fn redeemed_activations_round_trip_and_month_expires_locally() {
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join("supershare");
    let storage = Storage::at(path.clone());
    let start = UNIX_EPOCH + Duration::from_hours(500_000);

    let long_term = Activation::Redeemed {
        entitlement: Entitlement::LongTerm,
    };
    storage.save(long_term);
    let raw = fs::read_to_string(&path).unwrap();
    assert!(raw.starts_with("v2\n"), "{raw:?}");
    assert!(raw.contains("source=redeemed\n"), "{raw:?}");
    assert!(!raw.contains("payment="), "{raw:?}");
    assert_eq!(storage.load(start + MONTH_DURATION * 24), Some(long_term));

    let month = Activation::Redeemed {
        entitlement: Entitlement::Month {
            expires: start + MONTH_DURATION,
        },
    };
    storage.save(month);
    assert_eq!(
        storage.load(start + MONTH_DURATION - Duration::from_secs(1)),
        Some(month)
    );
    assert_eq!(storage.load(start + MONTH_DURATION), None);
    assert!(!path.exists());
}

#[test]
fn corrupt_or_inconsistent_records_are_ignored() {
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join("supershare");
    let storage = Storage::at(path.clone());
    let now = UNIX_EPOCH + Duration::from_hours(500_000);

    for invalid in [
        "v1\nplan=long_term\npayment=alipay\nexpires=never\n",
        "v3\nsource=purchased\nplan=long_term\npayment=alipay\nexpires=never\n",
        "v2\nplan=long_term\npayment=alipay\nexpires=never\n",
        "v2\nsource=unknown\nplan=long_term\npayment=alipay\nexpires=never\n",
        "v2\nsource=purchased\nplan=long_term\nexpires=never\n",
        "v2\nsource=redeemed\nplan=long_term\npayment=alipay\nexpires=never\n",
        "v2\nsource=purchased\nplan=month\npayment=alipay\nexpires=never\n",
        "v2\nsource=redeemed\nplan=month\nexpires=never\n",
        "v2\nsource=purchased\nplan=long_term\npayment=alipay\nexpires=1900000000\n",
        "v2\nsource=redeemed\nplan=long_term\nexpires=1900000000\n",
        "v2\nsource=purchased\nplan=long_term\npayment=unknown\nexpires=never\n",
        "garbage",
    ] {
        fs::write(&path, invalid).unwrap();
        assert_eq!(
            storage.load(now),
            None,
            "expected rejection for {invalid:?}"
        );
    }
}

#[test]
fn state_expiration_resets_enabled_page_back_to_offer() {
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let mut state = State::default();
    assert!(!state.has_deadline());
    assert_eq!(state.check_expiration(start), ExpirationCheck::NoDeadline);

    state.enable(Plan::Month, Payment::WeChat, start);
    state.enter();
    assert!(state.enabled());
    assert!(state.has_deadline());
    assert_eq!(
        state.check_expiration(start + Duration::from_mins(1)),
        ExpirationCheck::Pending {
            remaining: MONTH_DURATION.checked_sub(Duration::from_mins(1)).unwrap(),
        }
    );
    assert_eq!(
        state.check_expiration(start + Duration::from_secs(10)),
        ExpirationCheck::Pending {
            remaining: MONTH_DURATION.checked_sub(Duration::from_secs(10)).unwrap(),
        }
    );
    assert!(state.enabled());

    assert_eq!(
        state.check_expiration(start + MONTH_DURATION),
        ExpirationCheck::Expired
    );
    assert!(!state.enabled());
    assert!(!state.has_deadline());
    assert_eq!(state.page, crate::supershare::state::Page::default());
    assert_eq!(
        state.check_expiration(start + MONTH_DURATION),
        ExpirationCheck::NoDeadline
    );
}

#[test]
fn state_expiration_tracks_current_activation_after_renewal_or_upgrade() {
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let mut state = State::default();
    state.enable(Plan::Month, Payment::Alipay, start);

    // Renewing while active extends from the remaining deadline rather than resetting to now.
    let renewal = start + Duration::from_hours(24);
    state.enable(Plan::Month, Payment::WeChat, renewal);
    assert!(state.has_deadline());
    assert_eq!(
        state.check_expiration(start + MONTH_DURATION),
        ExpirationCheck::Pending {
            remaining: MONTH_DURATION,
        }
    );

    // Upgrading to long-term removes any expiration deadline.
    state.enable(Plan::LongTerm, Payment::Kofi, renewal);
    assert!(!state.has_deadline());
    assert_eq!(
        state.check_expiration(start + MONTH_DURATION * 24),
        ExpirationCheck::NoDeadline
    );
    assert!(state.enabled());
}

#[test]
fn month_confirmation_after_long_term_persists_as_long_term() {
    let temp = tempfile::tempdir().unwrap();
    let storage = Storage::at(temp.path().join("supershare"));
    let start = UNIX_EPOCH + Duration::from_hours(500_000);
    let mut state = State::default();

    storage.save(state.enable(Plan::LongTerm, Payment::Alipay, start));
    let saved = state.enable(
        Plan::Month,
        Payment::WeChat,
        start + Duration::from_hours(24),
    );
    storage.save(saved);

    assert_eq!(storage.load(start + MONTH_DURATION * 24), Some(saved));
}

#[test]
fn duplicate_or_masked_invalid_keys_are_rejected() {
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join("supershare");
    let storage = Storage::at(path.clone());
    let now = UNIX_EPOCH + Duration::from_hours(500_000);

    for invalid in [
        "v2\nsource=redeemed\nsource=redeemed\nplan=long_term\nexpires=never\n",
        "v2\nsource=purchased\nsource=redeemed\nplan=long_term\npayment=alipay\nexpires=never\n",
        "v2\nsource=unknown\nsource=redeemed\nplan=long_term\nexpires=never\n",
        "v2\nsource=purchased\nplan=month\nplan=long_term\npayment=alipay\nexpires=never\n",
        "v2\nsource=purchased\nplan=long_term\nplan=long_term\npayment=alipay\nexpires=never\n",
        "v2\nsource=purchased\nplan=invalid\nplan=long_term\npayment=alipay\nexpires=never\n",
        "v2\nsource=purchased\nplan=long_term\nplan=invalid\npayment=alipay\nexpires=never\n",
        "v2\nsource=purchased\nplan=long_term\npayment=alipay\npayment=kofi\nexpires=never\n",
        "v2\nsource=purchased\nplan=long_term\npayment=unknown\npayment=alipay\nexpires=never\n",
        "v2\nsource=purchased\nplan=long_term\npayment=alipay\nexpires=never\nexpires=never\n",
        "v2\nsource=purchased\nplan=month\npayment=alipay\nexpires=1900000000\nexpires=1900000001\n",
        "v2\nsource=purchased\nplan=month\npayment=alipay\nexpires=bad\nexpires=1900000000\n",
    ] {
        fs::write(&path, invalid).unwrap();
        let logs = capture_logs(|| {
            assert_eq!(
                storage.load(now),
                None,
                "expected rejection for {invalid:?}"
            );
        });
        assert!(
            logs.contains("supershare.storage_corrupt"),
            "expected corrupt warning for {invalid:?}, got: {logs}"
        );
    }
}

#[test]
fn reordered_keys_and_crlf_records_load_cleanly() {
    let temp = tempfile::tempdir().unwrap();
    let path = temp.path().join("supershare");
    let storage = Storage::at(path.clone());
    let now = UNIX_EPOCH + Duration::from_hours(500_000);

    fs::write(
        &path,
        "v2\r\n\r\nexpires=never\r\npayment=kofi\r\nplan=long_term\r\nsource=purchased\r\n",
    )
    .unwrap();
    assert_eq!(
        storage.load(now),
        Some(Activation::new(Plan::LongTerm, Payment::Kofi, now))
    );

    fs::write(
        &path,
        "v2\r\n\r\nexpires=never\r\nplan=long_term\r\nsource=redeemed\r\n",
    )
    .unwrap();
    assert_eq!(
        storage.load(now),
        Some(Activation::Redeemed {
            entitlement: Entitlement::LongTerm,
        })
    );
}

#[test]
fn local_dir_resolves_channel_scoped_file_storage() {
    let base = PathBuf::from("local-data");
    for (channel, segment) in [
        (InstallChannel::Development, "development"),
        (InstallChannel::Release, "release"),
    ] {
        let storage = Storage::from_local_dir(Some(base.clone()), channel);
        assert_eq!(
            storage,
            Storage::File(
                base.join("windshare")
                    .join("desktop")
                    .join(segment)
                    .join("supershare")
            )
        );
    }
    assert_eq!(
        Storage::local_install(),
        Storage::from_local_dir(dirs::data_local_dir(), InstallChannel::current())
    );
}

#[test]
fn missing_local_dir_degrades_to_unavailable_with_warnings() {
    let now = UNIX_EPOCH + Duration::from_hours(500_000);
    let activation = Activation::new(Plan::LongTerm, Payment::Kofi, now);

    let logs = capture_logs(|| {
        let storage = Storage::from_local_dir(None, InstallChannel::Release);
        assert_eq!(storage, Storage::Unavailable);
        assert_eq!(storage.load(now), None);
        storage.save(activation);
        storage.clear();
    });

    assert!(logs.contains("supershare.storage_unavailable"), "{logs}");
    assert!(logs.contains("channel=\"release\""), "{logs}");
    assert!(logs.contains("supershare.storage_load_failed"), "{logs}");
    assert!(logs.contains("supershare.storage_save_failed"), "{logs}");
    assert!(logs.contains("supershare.storage_clear_failed"), "{logs}");
    assert!(logs.contains("local_data_dir_unavailable"), "{logs}");
}

#[test]
fn ephemeral_storage_is_a_silent_noop() {
    let now = UNIX_EPOCH + Duration::from_hours(500_000);
    let logs = capture_logs(|| {
        let storage = Storage::ephemeral();
        assert_eq!(storage, Storage::Ephemeral);
        storage.save(Activation::new(Plan::LongTerm, Payment::Kofi, now));
        assert_eq!(storage.load(now), None);
        storage.clear();
    });
    assert!(logs.is_empty(), "expected no logs, got: {logs}");
}
