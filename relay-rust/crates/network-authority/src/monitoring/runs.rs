use serde::{Deserialize, Serialize};

#[derive(Clone, Copy, Debug, Serialize, Deserialize, PartialEq, Eq)]
pub struct Interval {
    pub start: u64,
    pub end: u64,
}

impl Interval {
    fn seconds(self) -> u64 {
        self.end.saturating_sub(self.start)
    }
}

// The two edges, total and maximum suffice to concatenate UTC buckets
// without storing an event log, even if neither edge is a local maximum.
#[derive(Clone, Copy, Serialize, Deserialize)]
pub(super) struct Runs {
    pub seconds: u64,
    first: Interval,
    last: Interval,
    pub longest: Interval,
}

impl Runs {
    pub fn append(self, history: &mut Option<Self>) {
        *history = Some(history.map_or(self, |previous| previous.join(self)));
    }

    pub fn single(run: Interval) -> Self {
        Self {
            seconds: run.seconds(),
            first: run,
            last: run,
            longest: run,
        }
    }

    pub fn join(self, next: Self) -> Self {
        let adjacent = self.last.end == next.first.start;
        let boundary = if adjacent {
            Interval {
                start: self.last.start,
                end: next.first.end,
            }
        } else {
            next.first
        };
        let priority = |run: Interval| (run.seconds(), run.start);
        let mut longest = self.longest;
        for candidate in [boundary, next.longest] {
            if priority(candidate) > priority(longest) {
                longest = candidate;
            }
        }
        Self {
            seconds: self.seconds.saturating_add(next.seconds),
            first: if adjacent && self.first == self.last {
                boundary
            } else {
                self.first
            },
            last: if next.first == next.last {
                boundary
            } else {
                next.last
            },
            longest,
        }
    }
}
