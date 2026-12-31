use super::{
    MINUTE,
    runs::{Interval, Runs},
    timeouts::Timeouts,
};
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

    pub fn gaps(&self, start: u64, end: u64) -> impl Iterator<Item = Interval> {
        let mut cursor = start;
        self.during(start, end)
            .chain(std::iter::once((end, end)))
            .filter_map(move |(from, to)| {
                let start = std::mem::replace(&mut cursor, to);
                (start < from).then_some(Interval { start, end: from })
            })
    }

    pub fn since(&self, start: u64) -> Self {
        Self(self.during(start, u64::MAX).collect())
    }

    pub fn limit_runs(&mut self, limit: usize) -> Option<u64> {
        (self.0.len() > limit).then(|| self.0.remove(0).1)
    }
}

// Fleet rows are the transaction's evidence for both API and node data.
// Only full minutes inside a single collector lifetime can prove silence.
#[derive(Default, Serialize, Deserialize)]
pub(super) struct Collection {
    pub collected: Minutes,
    #[serde(default, skip_serializing_if = "Minutes::is_empty")]
    pub lost: Minutes,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub timeouts: Option<Timeouts>,
}

impl Collection {
    pub fn is_empty(&self) -> bool {
        self.collected.is_empty() && self.lost.is_empty()
    }

    pub fn report(&self, expected: &Minutes) -> CollectionMinutes {
        self.report_with(expected, &self.collected)
    }

    pub fn report_with(&self, expected: &Minutes, verified: &Minutes) -> CollectionMinutes {
        let collected = verified.overlap(expected);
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

#[derive(Default)]
pub(super) struct Gaps {
    unknown: Option<Runs>,
    lost: Option<Runs>,
}

impl Gaps {
    // Only minutes owed by the historical roster can establish a relay
    // observation gap. A confirmed loss splits an otherwise unknown run.
    pub fn extend(&mut self, expected: &Minutes, collection: &Collection) {
        for &(from, to) in &expected.0 {
            for gap in collection.collected.gaps(from, to) {
                for (start, end) in collection.lost.during(gap.start, gap.end) {
                    Runs::single(Interval { start, end }).append(&mut self.lost);
                }
                for unknown in collection.lost.gaps(gap.start, gap.end) {
                    Runs::single(unknown).append(&mut self.unknown);
                }
            }
        }
    }

    pub fn longest(self) -> Option<LongestGaps> {
        (self.unknown.is_some() || self.lost.is_some()).then(|| LongestGaps {
            unknown: self.unknown.map(|runs| runs.longest),
            lost: self.lost.map(|runs| runs.longest),
        })
    }
}

#[derive(Serialize)]
pub struct LongestGaps {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub unknown: Option<Interval>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub lost: Option<Interval>,
}
