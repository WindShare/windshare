use std::collections::VecDeque;
use windshare_relay_access::usage::{DayIntervalMs, MAX_RECORD_INTERVALS};

/// Keep the newest disjoint ranges exact. A very old clock correction into a
/// compacted gap can be free, but can never charge a previously published range.
#[derive(Default)]
pub(super) struct Coverage(VecDeque<DayIntervalMs>);

impl Coverage {
    pub(super) fn record(
        &mut self,
        range: DayIntervalMs,
        mut publish: impl FnMut(DayIntervalMs),
    ) -> u64 {
        let DayIntervalMs(start, end) = range;
        match self.0.back_mut() {
            Some(last) if start == last.1 => last.1 = end,
            Some(last) if start < last.1 => {
                return self.insert_earlier(range, publish);
            }
            _ => self.0.push_back(DayIntervalMs(start, end)),
        }
        self.bound_history();
        publish(range);
        range.duration_ms()
    }

    fn insert_earlier(
        &mut self,
        range: DayIntervalMs,
        mut publish: impl FnMut(DayIntervalMs),
    ) -> u64 {
        // Only a clock correction takes this path. Publish exactly the gaps that
        // were debited, even if an earlier part is already in the durable outbox.
        let first = self.0.partition_point(|r| r.1 < range.0);
        let mut cursor = range.0;
        let mut merged = range;
        let mut added = 0;
        let mut emit = |from: u32, to: u32| {
            if from < to {
                publish(DayIntervalMs(from, to));
                added += u64::from(to - from);
            }
        };
        let mut after = first;
        while let Some(&previous) = self.0.get(after) {
            if previous.0 > range.1 {
                break;
            }
            if previous.0 <= range.0 && previous.1 >= range.1 {
                return 0;
            }
            emit(cursor, previous.0);
            cursor = previous.1;
            merged.0 = merged.0.min(previous.0);
            merged.1 = merged.1.max(previous.1);
            after += 1;
        }
        emit(cursor, range.1);
        self.0.drain(first..after);
        self.0.insert(first, merged);
        self.bound_history();
        added
    }

    fn bound_history(&mut self) {
        if self.0.len() > MAX_RECORD_INTERVALS {
            let oldest = self.0.pop_front().expect("over budget");
            self.0[0].0 = oldest.0;
        }
    }
}
