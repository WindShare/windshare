use super::{Console, Digest, Reply, Result, random};
use rusqlite::{Connection, params};
use serde_json::json;
use windshare_relay_console::{ADMIN_SESSION_LIFETIME_MS, text_id};

pub(super) fn initialized(db: &Connection) -> Result<bool> {
    Ok(
        db.query_row("SELECT EXISTS(SELECT 1 FROM console_owner)", [], |r| {
            r.get(0)
        })?,
    )
}

pub(super) fn authenticated(db: &Connection, session: &str, now: u64) -> Result<bool> {
    if session.is_empty() {
        return Ok(false);
    }
    Ok(db.query_row(
        "SELECT EXISTS(SELECT 1 FROM console_sessions WHERE digest=?1 AND expires>?2)",
        params![
            Digest::of(session.as_bytes()).0.as_slice(),
            i64::try_from(now)?
        ],
        |r| r.get(0),
    )?)
}

pub(super) fn sign_in(db: &Connection, now: u64) -> Result<Reply> {
    let secret = text_id(&random::<32>()?);
    db.execute(
        "INSERT INTO console_sessions VALUES(?1,?2)",
        params![
            Digest::of(secret.as_bytes()).0.as_slice(),
            i64::try_from(now.saturating_add(ADMIN_SESSION_LIFETIME_MS))?
        ],
    )?;
    Ok(Reply {
        cookie: Some(secret),
        ..Reply::ok(json!({"ok":true}))
    })
}

impl Console {
    pub(super) fn logout(db: &Connection, session: &str) -> Result<Reply> {
        db.execute(
            "DELETE FROM console_sessions WHERE digest=?1",
            [Digest::of(session.as_bytes()).0.as_slice()],
        )?;
        Ok(Reply {
            cookie: Some(String::new()),
            ..Reply::ok(json!({"ok":true}))
        })
    }
}
