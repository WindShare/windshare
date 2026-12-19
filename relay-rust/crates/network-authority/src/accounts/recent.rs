//! A dense minute of alternating 1 ms bursts can exceed the daily interval
//! budget on its own. Only fragmented days pay for a bounded exact bitmap.
use anyhow::{Result, ensure};
use base64::{Engine, engine::general_purpose::STANDARD_NO_PAD};
use serde::{Deserialize, Serialize};
use windshare_relay_access::usage::{
    DAY_MILLIS, DayIntervalMs, MILLIS_PER_SECOND, REPORT_INTERVAL_SECONDS,
};

// Adjacent reporting cycles can arrive out of order across different nodes.
// Anchor to service time so a delayed retry cannot age the index by itself.
const WINDOW_MS: u64 = 2 * REPORT_INTERVAL_SECONDS * MILLIS_PER_SECOND;

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Recent {
    start_ms: u32,
    bits: String,
}

impl Recent {
    pub(super) fn split(intervals: &mut Vec<DayIntervalMs>) -> Option<Self> {
        let end = intervals.last().expect("fragmented day").1;
        let cutoff = u64::from(end).saturating_sub(WINDOW_MS);
        // A range crossing the cutoff stays whole. Only gaps *before* it can
        // be compacted, and the most recent boundary remains lossless.
        let index = intervals.partition_point(|span| u64::from(span.0) < cutoff);
        let start_ms = intervals.get(index)?.0;
        let mut bits = vec![0_u8; ((end - start_ms) as usize).div_ceil(u8::BITS as usize)];
        for DayIntervalMs(from, to) in intervals.drain(index..) {
            for offset in (from - start_ms)..(to - start_ms) {
                bits[(offset / u8::BITS) as usize] |= 1 << (offset % u8::BITS);
            }
        }
        Some(Self {
            start_ms,
            bits: STANDARD_NO_PAD.encode(bits),
        })
    }

    pub(super) fn restore(&self, intervals: &mut Vec<DayIntervalMs>) -> Result<()> {
        let bytes = STANDARD_NO_PAD.decode(&self.bits)?;
        ensure!(
            !bytes.is_empty()
                && u64::from(self.start_ms) < DAY_MILLIS
                && (bytes.len() as u64) * u64::from(u8::BITS) <= WINDOW_MS
                && intervals.last().is_none_or(|last| last.1 < self.start_ms),
            "invalid recent priority bitmap"
        );
        let mut cursor = self.start_ms;
        let mut open = None;
        for byte in bytes {
            for bit in 0..u8::BITS {
                if byte & (1 << bit) != 0 {
                    open.get_or_insert(cursor);
                } else if let Some(start) = open.take() {
                    intervals.push(DayIntervalMs(start, cursor));
                }
                cursor += 1;
            }
        }
        if let Some(start) = open {
            intervals.push(DayIntervalMs(start, cursor));
        }
        ensure!(
            intervals
                .last()
                .is_some_and(|span| u64::from(span.1) <= DAY_MILLIS),
            "recent priority outside accounting day"
        );
        Ok(())
    }
}
