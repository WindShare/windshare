use anyhow::{Result, ensure};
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
        let envelope = Batch {
            id: [255; 16],
            node,
            issuer,
            created_at,
            body: ReportBody::Usage {
                seq: NonZeroU64::new(MAX_USAGE_SEQ).expect("positive sequence limit"),
                records: Vec::new(),
            },
        };
        Ok(Self {
            empty_signed_bytes: serde_json::to_vec(&envelope)?.len()
                + ed25519_dalek::Signature::BYTE_SIZE,
        })
    }

    pub(super) const fn fits(&self, records_json_bytes: usize) -> bool {
        self.empty_signed_bytes + records_json_bytes - 2 <= MAX_REPORT_BYTES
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
