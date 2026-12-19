use crate::{
    Authority, Environment, Store,
    store::{key, load, save},
};
use anyhow::{Result, anyhow};
use windshare_relay_access::blocks::{BlockEntry, Blocks, PAGE_ENTRIES, PageResult};

const VERSION: &str = "block-version";
const ENTRIES: &str = "block/";
const ACCOUNTS: &str = "block/account";
const SHARES: &str = "block/share";
fn entry_key(entry: BlockEntry) -> String {
    match entry {
        BlockEntry::Account(id) => key(ACCOUNTS, &id),
        BlockEntry::Share(id) => key(SHARES, &id),
    }
}

impl<R: Store, E: Environment> Authority<R, E> {
    pub(crate) fn block_version(&self) -> Result<u64> {
        Ok(load(&self.store, VERSION)?.unwrap_or(0))
    }

    pub(crate) fn blocked(&self, entry: BlockEntry) -> Result<bool> {
        self.store.exists(&entry_key(entry))
    }

    pub(crate) fn set_block(&mut self, entry: BlockEntry, blocked: bool) -> Result<bool> {
        if self.blocked(entry)? == blocked {
            return Ok(false);
        }
        let version = self
            .block_version()?
            .checked_add(1)
            .ok_or_else(|| anyhow!("block version exhausted"))?;
        let key = entry_key(entry);
        if blocked {
            save(&mut self.store, &key, &entry)?;
        } else {
            self.store.delete(&key)?;
        }
        save(&mut self.store, VERSION, &version)?;
        tracing::debug!(event = "block_version_advanced", ?entry, blocked, version);
        Ok(true)
    }

    pub(crate) fn block_page_at(
        &self,
        version: u64,
        after: Option<BlockEntry>,
    ) -> Result<PageResult> {
        let current = self.block_version()?;
        if current != version {
            return Ok(PageResult::Superseded { version: current });
        }
        let after = after.map(entry_key);
        let mut rows = self
            .store
            .scan_after(ENTRIES, after.as_deref(), Some(PAGE_ENTRIES + 1))?;
        let more = rows.len() > PAGE_ENTRIES;
        rows.truncate(PAGE_ENTRIES);
        let entries = rows
            .into_iter()
            .map(|(_, value)| Ok(serde_json::from_str(&value)?))
            .collect::<Result<_>>()?;
        Ok(PageResult::Page { entries, more })
    }

    pub(crate) fn blocks(&self) -> Result<Blocks> {
        let mut blocks = Blocks {
            version: self.block_version()?,
            ..Blocks::default()
        };
        for (_, value) in self.store.scan(ENTRIES, None)? {
            blocks.insert(serde_json::from_str(&value)?);
        }
        Ok(blocks)
    }
}
