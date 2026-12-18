use crate::persistence::{AuthorityRow, Image};
use anyhow::{Result, anyhow, ensure};
use serde::{Serialize, de::DeserializeOwned};
use std::{cell::Cell, num::NonZeroU64, rc::Rc};
use windshare_relay_core::{
    authority::{self, StoredAuthority},
    share::{Identity, Storage},
};
use worker::{SqlStorage, SqlStorageValue, State};

pub const IMAGE: &str = "identity";
const AUTHORITY: &str = "authority";

pub fn api<T>(result: worker::Result<T>) -> Result<T> {
    result.map_err(|error| anyhow!("{error}"))
}

#[derive(Clone)]
pub struct Database {
    sql: SqlStorage,
    has_schema: Rc<Cell<bool>>,
}

impl Database {
    pub fn open(state: &State) -> Result<Self> {
        let sql = state.storage().sql();
        let cursor = api(sql.exec(
            "SELECT 1 FROM sqlite_schema WHERE type='table' AND name='relay_lifecycle'",
            None,
        ))?;
        let exists = api(cursor.raw().next().transpose())?.is_some();
        Ok(Self {
            sql,
            has_schema: Rc::new(Cell::new(exists)),
        })
    }

    pub fn has_schema(&self) -> bool {
        self.has_schema.get()
    }

    /// Administrative fences and unknown rows must outlive an idle share.
    pub fn can_collect(&self) -> Result<bool> {
        if !self.has_schema() {
            return Ok(true);
        }
        let cursor = api(self.sql.exec(
            "SELECT 1 FROM relay_lifecycle WHERE key<>? LIMIT 1",
            Some(vec![IMAGE.into()]),
        ))?;
        Ok(api(cursor.raw().next().transpose())?.is_none())
    }

    pub fn bytes(&self, key: &str) -> Result<Option<Vec<u8>>> {
        if !self.has_schema() {
            return Ok(None);
        }
        let cursor = api(self.sql.exec(
            "SELECT value FROM relay_lifecycle WHERE key=?",
            Some(vec![key.into()]),
        ))?;
        let row = api(cursor.raw().next().transpose())?;
        row.map_or_else(
            || Ok(None),
            |row| match row.as_slice() {
                [SqlStorageValue::Blob(bytes)] => Ok(Some(bytes.clone())),
                _ => Err(anyhow!("invalid storage row")),
            },
        )
    }

    pub fn get<T: DeserializeOwned>(&self, key: &str) -> Result<Option<T>> {
        self.bytes(key)?
            .map(|bytes| serde_json::from_slice(&bytes).map_err(Into::into))
            .transpose()
    }

    pub fn put(&self, key: &str, value: &impl Serialize) -> Result<()> {
        self.put_bytes(key, &serde_json::to_vec(value)?)
    }

    pub fn put_bytes(&self, key: &str, bytes: &[u8]) -> Result<()> {
        if !self.has_schema() {
            api(self.sql.exec(
                "CREATE TABLE IF NOT EXISTS relay_lifecycle (key TEXT PRIMARY KEY, value BLOB NOT NULL) STRICT",
                None,
            ))?;
            self.has_schema.set(true);
        }
        api(self.sql.exec(
            "INSERT INTO relay_lifecycle(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value",
            Some(vec![key.into(), bytes.to_vec().into()]),
        ))?;
        Ok(())
    }

    pub fn new_image(&self, route: &crate::config::Route) -> Result<Image> {
        ensure!(
            self.bytes(AUTHORITY)?.is_none(),
            "identity missing from nonempty storage"
        );
        let epoch = NonZeroU64::new(u64::from_be_bytes(super::io::random()?))
            .ok_or_else(|| anyhow!("zero storage epoch"))?;
        Ok(Image::new(route, epoch))
    }

    pub fn route_absent(&self) -> Result<bool> {
        Ok(self.bytes(IMAGE)?.is_none() && self.bytes(AUTHORITY)?.is_none())
    }

    pub fn authority(&self, identity: Identity) -> Result<Option<StoredAuthority>> {
        self.get::<AuthorityRow>(AUTHORITY)?
            .map(|row| row.decode(identity.relay, identity.share))
            .transpose()
    }

    pub fn execute(
        &self,
        identity: Identity,
        operation: &Storage,
    ) -> Result<Option<StoredAuthority>> {
        let current = self.authority(identity)?;
        let next = authority::apply(identity.relay, identity.share, current.as_ref(), operation)
            .map_err(|error| anyhow!("authority transition: {error:?}"))?;
        if current == next {
            return Ok(current);
        }
        // A complete row is replaced by one synchronous SQL statement. Automatic
        // transactions/output gates couple this write to all later sends in the event.
        if let Some(next) = &next {
            self.put(AUTHORITY, &AuthorityRow::new(next))?;
        } else {
            api(self.sql.exec(
                "DELETE FROM relay_lifecycle WHERE key=?",
                Some(vec![AUTHORITY.into()]),
            ))?;
        }
        Ok(next)
    }
}
