use super::MINUTE;
use serde::{Deserialize, Serialize};

// Absolute half-open UTC runs usually cost one pair per period. Positions,
// unlike counts, let us intersect evidence with historical relay lifetimes.
#[derive(Clone, Default, Serialize, Deserialize)]
#[serde(try_from = "Vec<(u64, u64)>")]
pub(super) struct Minutes(Vec<(u64, u64)>);

impl TryFrom<Vec<(u64, u64)>> for Minutes {
    type Error = &'static str;

    fn try_from(runs: Vec<(u64, u64)>) -> Result<Self, Self::Error> {
        // The binary searches below require sorted, non-overlapping runs.
        let mut previous = 0;
        for &(from, to) in &runs {
            if from < previous
                || from >= to
                || !from.is_multiple_of(MINUTE)
                || !to.is_multiple_of(MINUTE)
            {
                return Err("invalid monitoring minute range");
            }
            previous = to;
        }
        Ok(Self(runs))
    }
}

impl Minutes {
    pub fn is_empty(&self) -> bool {
        self.0.is_empty()
    }

    pub fn include(&mut self, start: u64, end: u64) {
        if start >= end {
            return;
        }
        let first = self.0.partition_point(|&(_, to)| to < start);
        let last = self.0.partition_point(|&(from, _)| from <= end);
        if first == last {
            self.0.insert(first, (start, end));
        } else {
            self.0[first] = (start.min(self.0[first].0), end.max(self.0[last - 1].1));
            self.0.drain(first + 1..last);
        }
    }

    pub fn len(&self) -> u64 {
        self.0
            .iter()
            .map(|&(start, end)| (end - start) / MINUTE)
            .sum()
    }

    pub fn during(&self, start: u64, end: u64) -> impl Iterator<Item = (u64, u64)> {
        let first = self.0.partition_point(|&(_, to)| to <= start);
        self.0[first..]
            .iter()
            .copied()
            .take_while(move |&(from, _)| start < end && from < end)
            .map(move |(from, to)| (from.max(start), to.min(end)))
    }

    pub fn overlap(&self, expected: &Self) -> u64 {
        expected
            .0
            .iter()
            .flat_map(|&(start, end)| self.during(start, end))
            .map(|(from, to)| (to - from) / MINUTE)
            .sum()
    }

    pub fn since(&self, start: u64) -> Self {
        Self(self.during(start, u64::MAX).collect())
    }

    pub fn gaps(&self, start: u64, end: u64, mut visit: impl FnMut(u64, u64)) {
        let mut cursor = start;
        for (from, to) in self.during(start, end) {
            if from > cursor {
                visit(cursor, from);
            }
            cursor = cursor.max(to);
        }
        if cursor < end {
            visit(cursor, end);
        }
    }
}

// Fleet rows are the transaction's evidence for both API and node data.
// No batch, a partial startup minute or a pre-ledger row proves neither
// a healthy collector nor a relay failure.
#[derive(Default, Serialize, Deserialize)]
pub(super) struct Collection {
    pub collected: Minutes,
    #[serde(default, skip_serializing_if = "Minutes::is_empty")]
    pub lost: Minutes,
}

impl Collection {
    pub fn is_empty(&self) -> bool {
        self.collected.is_empty() && self.lost.is_empty()
    }

    pub fn since(&self, start: u64) -> Self {
        Self {
            collected: self.collected.since(start),
            lost: self.lost.clone(),
        }
    }

    pub fn report(&self, expected: &Minutes) -> CollectionMinutes {
        let collected = self.collected.overlap(expected);
        let lost = self.lost.overlap(expected);
        let expected = expected.len();
        CollectionMinutes {
            expected,
            collected,
            lost,
            unknown: expected.saturating_sub(collected + lost),
        }
    }
}

#[derive(Debug, Serialize, PartialEq, Eq)]
pub struct CollectionMinutes {
    pub expected: u64,
    pub collected: u64,
    pub lost: u64,
    pub unknown: u64,
}
