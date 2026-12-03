use anyhow::{Result, ensure};
use ed25519_dalek::Signature;
use std::num::NonZeroU64;
use windshare_relay_access::{
    Issuer,
    usage::{
        Batch, MAX_RECORD_INTERVALS, MAX_REPORT_BYTES, MAX_USAGE_SEQ, ReportBody,
        USAGE_BATCH_ENTRIES, UsageRecord,
    },
};

/// Stamping happens later. Reserve room for the longest possible id and sequence now.
pub struct Budget {
    empty_signed_bytes: usize,
}

impl Budget {
    pub(crate) fn new(issuer: Issuer, node: [u8; 32], created_at: u64) -> Result<Self> {
        Self::for_seq(
            issuer,
            node,
            created_at,
            NonZeroU64::new(MAX_USAGE_SEQ).expect("positive sequence limit"),
        )
    }

    fn for_seq(issuer: Issuer, node: [u8; 32], created_at: u64, seq: NonZeroU64) -> Result<Self> {
        let envelope = Batch {
            id: [255; 16],
            node,
            issuer,
            created_at,
            body: ReportBody::Usage {
                seq,
                records: Vec::new(),
            },
        };
        Ok(Self {
            empty_signed_bytes: serde_json::to_vec(&envelope)?.len() + Signature::BYTE_SIZE,
        })
    }

    pub(super) const fn fits(&self, records_json_bytes: usize) -> bool {
        records_json_bytes >= 2
            && self
                .empty_signed_bytes
                .saturating_sub(2)
                .saturating_add(records_json_bytes)
                <= MAX_REPORT_BYTES
    }

    /// Checks whether an unstamped outbox row fits within `MAX_REPORT_BYTES` once stamped at
    /// `next_seq` with any random batch ID. Uses `raw_records_bytes` as an O(1) fast path and
    /// re-serializes only when non-compact JSON or boundary rows fail the fast check.
    pub(super) fn fits_unstamped(
        issuer: Issuer,
        node: [u8; 32],
        created_at: u64,
        next_seq: NonZeroU64,
        raw_records_bytes: usize,
        records: &[UsageRecord],
    ) -> Result<bool> {
        let budget = Self::for_seq(issuer, node, created_at, next_seq)?;
        if budget.fits(raw_records_bytes) {
            return Ok(true);
        }
        Ok(budget.fits(serde_json::to_vec(records)?.len()))
    }

    /// Checks whether an already-stamped usage `Batch` fits within `MAX_REPORT_BYTES` on the wire.
    /// Uses worst-case `Budget` plus `raw_records_bytes` as a fast path so normal rows skip
    /// re-serialization while boundary stamped rows are judged by their exact signed wire size.
    pub(super) fn fits_stamped(batch: &Batch, raw_records_bytes: usize) -> Result<bool> {
        debug_assert!(matches!(batch.body, ReportBody::Usage { .. }));
        let budget = Self::new(batch.issuer, batch.node, batch.created_at)?;
        if budget.fits(raw_records_bytes) {
            return Ok(true);
        }
        Ok(serde_json::to_vec(batch)?
            .len()
            .saturating_add(Signature::BYTE_SIZE)
            <= MAX_REPORT_BYTES)
    }

    pub(crate) fn split(&self, records: Vec<UsageRecord>) -> Result<Vec<Vec<UsageRecord>>> {
        let mut batches = Vec::new();
        let mut batch = Vec::new();
        let mut size = self.empty_signed_bytes;
        let mut push = |record: UsageRecord| -> Result<()> {
            let bytes = serde_json::to_vec(&record)?.len();
            ensure!(
                self.empty_signed_bytes + bytes <= MAX_REPORT_BYTES,
                "oversized usage record"
            );
            if batch.len() == USAGE_BATCH_ENTRIES
                || size + usize::from(!batch.is_empty()) + bytes > MAX_REPORT_BYTES
            {
                batches.push(std::mem::take(&mut batch));
                size = self.empty_signed_bytes;
            }
            size += usize::from(!batch.is_empty()) + bytes;
            batch.push(record);
            Ok(())
        };
        for record in records {
            if record.priority_intervals.len() <= MAX_RECORD_INTERVALS {
                push(record)?;
            } else {
                let mut bytes = record.bytes;
                for intervals in record.priority_intervals.chunks(MAX_RECORD_INTERVALS) {
                    push(UsageRecord {
                        account: record.account,
                        day: record.day,
                        bytes: std::mem::take(&mut bytes),
                        priority_intervals: intervals.to_vec(),
                    })?;
                }
            }
        }
        if !batch.is_empty() {
            batches.push(batch);
        }
        Ok(batches)
    }
}
