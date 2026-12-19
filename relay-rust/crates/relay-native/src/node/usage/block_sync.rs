use super::{
    Reporter,
    backoff::{AuthorityError, Backoff, BackoffPolicy, FailureClass},
    sync::{StatusSignal, SyncSession, SyncStream},
};
use anyhow::{Result, ensure};
use tokio::sync::watch;
use windshare_relay_access::{
    Issuer,
    blocks::{self, BlockEntry, Blocks, PAGE_ENTRIES, PageRequest, PageResult},
    trust::Generation,
};

#[derive(Default)]
struct Snapshot {
    blocks: Blocks,
    after: Option<BlockEntry>,
}

enum PageOutcome {
    Page,
    Installed,
    Superseded(u64),
}

impl Snapshot {
    fn begin(&mut self, version: u64) {
        if self.blocks.version != version {
            *self = Self::default();
            self.blocks.version = version;
        }
    }

    fn append(&mut self, entries: Vec<BlockEntry>, more: bool) -> Result<()> {
        ensure!(
            entries.len() <= PAGE_ENTRIES && (!more || entries.len() == PAGE_ENTRIES),
            "invalid block page"
        );
        self.after = entries.last().copied();
        for entry in entries {
            ensure!(self.blocks.insert(entry), "duplicate block");
        }
        Ok(())
    }
}

impl Reporter {
    pub(super) async fn sync_blocks(
        &self,
        mut signals: watch::Receiver<StatusSignal>,
        policy: BackoffPolicy,
    ) {
        let issuer = self.authority.issuer().expect("validated authority issuer");
        while let Some(mut session) =
            SyncSession::begin(&mut signals, self.node.access.block_version(issuer), policy).await
        {
            let mut draft = Snapshot::default();
            // Only a complete snapshot settles contention. Successful intermediate
            // pages reset the HTTP retry budget independently.
            let mut contention: Option<Backoff> = None;
            while let Some(version) = session.pending(self.node.access.block_version(issuer)) {
                draft.begin(version);
                match self.fetch_block_page(issuer, &mut draft).await {
                    Ok(PageOutcome::Superseded(current)) => {
                        session.progress(current);
                        if let Some(backoff) = &mut contention {
                            let delay = backoff.record_failure(FailureClass::Transient, None);
                            tracing::warn!(
                                event = "block_sync_superseded_backoff",
                                ?issuer,
                                target_version = current,
                                attempt = backoff.attempts().saturating_add(1),
                                retry_in_secs = delay.as_secs()
                            );
                            session.wait(delay, false).await;
                        } else {
                            contention = Some(Backoff::new(policy));
                        }
                    }
                    Ok(PageOutcome::Installed) => {
                        contention = None;
                        session.progress(version);
                    }
                    Ok(PageOutcome::Page) => session.progress(version),
                    Err(error) => session.retry(SyncStream::Blocks, issuer, error).await,
                }
            }
        }
    }

    async fn fetch_block_page(
        &self,
        issuer: Issuer,
        draft: &mut Snapshot,
    ) -> Result<PageOutcome, AuthorityError> {
        let version = draft.blocks.version;
        let (generation, page) = self.block_page(issuer, version, draft.after).await?;
        match page {
            PageResult::Superseded { version: current } => {
                if current <= version {
                    return Err(AuthorityError::transient(anyhow::anyhow!(
                        "authority block version rollback"
                    )));
                }
                Ok(PageOutcome::Superseded(current))
            }
            PageResult::Page { entries, more } => {
                if let Err(error) = draft.append(entries, more) {
                    *draft = Snapshot::default();
                    return Err(error.into());
                }
                if !more {
                    self.install_blocks(issuer, generation, std::mem::take(draft).blocks)
                        .await?;
                    return Ok(PageOutcome::Installed);
                }
                Ok(PageOutcome::Page)
            }
        }
    }

    async fn block_page(
        &self,
        issuer: Issuer,
        version: u64,
        after: Option<BlockEntry>,
    ) -> Result<(Generation, PageResult), AuthorityError> {
        let request = PageRequest {
            id: super::super::identity::random()?,
            issuer,
            node: self.signing_key.verifying_key().to_bytes(),
            version,
            after,
        };
        let (signed, _) = self
            .post("/v1/node/blocks", blocks::BLOCKS_REQUEST_DOMAIN, &request)
            .await?;
        let (generation, reply) = self.node.access.verify_reply(
            signed,
            issuer,
            request.node,
            request.id,
            super::super::now().unsigned_abs(),
            blocks::BLOCKS_RESPONSE_DOMAIN,
        )?;
        Ok((generation, reply.result))
    }

    async fn install_blocks(
        &self,
        issuer: Issuer,
        generation: Generation,
        snapshot: Blocks,
    ) -> Result<()> {
        self.persist_generation(generation).await?;
        let store = self.store.clone();
        let snapshot = tokio::task::spawn_blocking(move || {
            store.save_blocks(issuer, &snapshot)?;
            Ok::<_, anyhow::Error>(snapshot)
        })
        .await??;
        self.node.access.apply_blocks(issuer, snapshot);
        Ok(())
    }
}
