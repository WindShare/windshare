use super::{
    Language,
    display_text::{sanitize_display_text, sanitize_invalid_catalog_name},
};
use std::{borrow::Cow, fmt::Write as _};
use windshare_host::{
    CollisionMembers, SiblingConflictKind, SourceOmission, SourceOmissionCause as Cause,
    SourceOmissionReason as Reason, SourceOmissions,
};

#[cfg(test)]
#[path = "omissions_tests.rs"]
mod tests;

pub struct OmissionSummary {
    pub heading: String,
    pub examples: Vec<OmissionExample>,
    pub path_hint: Option<&'static str>,
}

pub enum OmissionExample {
    Text(String),
    Path {
        label: String,
        parent: String,
        name: String,
    },
}

#[derive(Debug, PartialEq, Eq)]
enum CountPlacement {
    Implicit,
    Example,
    HeadingCandidate,
}

fn count_placement(omissions: &SourceOmissions, reason: Reason, total: u64) -> CountPlacement {
    let covered = omissions
        .preview()
        .iter()
        .filter(|item| item.cause.reason() == reason)
        .map(|item| match &item.cause {
            Cause::NameCollision { members, .. } => match members {
                CollisionMembers::Pair(_) => 2,
                CollisionMembers::Group { count, .. } => *count,
            },
            _ => 1,
        })
        .fold(0, u64::saturating_add);

    // The overall total already describes a sole visible reason. A rename
    // describes just its own group, so other groups need a separate total.
    if covered >= total || (covered > 0 && omissions.reason_counts.len() == 1) {
        CountPlacement::Implicit
    } else if covered == 0 || reason == Reason::NameCollision {
        CountPlacement::HeadingCandidate
    } else {
        CountPlacement::Example
    }
}

fn heading_count(omissions: &SourceOmissions) -> Option<(Reason, u64)> {
    omissions
        .reason_counts
        .iter()
        .filter_map(|(&reason, &total)| {
            (count_placement(omissions, reason, total) == CountPlacement::HeadingCandidate)
                .then_some((reason, total))
        })
        .max_by_key(|&(_, total)| total)
}

fn needs_location(item: &SourceOmission) -> bool {
    item.cause.reason().is_path_limit() || !item.parent_hint.is_empty()
}

// Only plain names can share a line. Each repair location and each rename
// needs its own space, even when two adjacent items have the same cause.
fn preview_groups(omissions: &SourceOmissions) -> impl Iterator<Item = &[SourceOmission]> {
    omissions.preview().chunk_by(|a, b| {
        a.cause == b.cause
            && !matches!(a.cause, Cause::NameCollision { .. })
            && !needs_location(a)
            && !needs_location(b)
    })
}

fn leaf_name(example: &SourceOmission) -> Cow<'_, str> {
    if matches!(example.cause, Cause::UnrepresentableName) {
        sanitize_invalid_catalog_name(&example.name)
    } else {
        sanitize_display_text(&example.name)
    }
}

fn display_name(example: &SourceOmission) -> Cow<'_, str> {
    let name = leaf_name(example);
    if example.parent_hint.is_empty() {
        return name;
    }
    let parent = sanitize_display_text(&example.parent_hint);
    Cow::Owned(format!("{parent}/{name}"))
}

// A card has room for one useful directory. Prefer the nearest one unless
// two previews would then show the same location. Details keep the host hint.
fn preview_parent(item: &SourceOmission, omissions: &SourceOmissions) -> String {
    // Other causes already carry only the host's disambiguating context.
    let hint = &item.parent_hint;
    let (true, Some((ancestors, nearest))) =
        (item.cause.reason().is_path_limit(), hint.rsplit_once('/'))
    else {
        return sanitize_display_text(hint).into_owned();
    };
    // Compare directories independently of the raw leaf spelling. Unicode
    // variants can look identical even when their byte sequences differ.
    if let Some(peer) = omissions.preview().iter().find(|other| {
        other.parent_hint != *hint && other.parent_hint.rsplit('/').next() == Some(nearest)
    }) {
        let mut shared = peer.parent_hint.rsplit('/').skip(1);
        for part in ancestors.rsplit('/') {
            if shared.next() != Some(part) && part != "…" {
                return format!("{}/…", sanitize_display_text(part));
            }
        }
    }
    format!("…/{}", sanitize_display_text(nearest))
}

const fn collision_reason(kind: SiblingConflictKind) -> (&'static str, &'static str) {
    use SiblingConflictKind::{CaseFold, Duplicate, Mixed, Normalization};
    match kind {
        CaseFold => ("same name ignoring case", "忽略大小写后重名"),
        Normalization => ("different Unicode forms", "Unicode 写法不同"),
        Duplicate => ("duplicate name", "名称重复"),
        Mixed => (
            "same name ignoring case and Unicode form",
            "忽略大小写和 Unicode 写法后重名",
        ),
    }
}

impl Language {
    fn omission_total(self, count: u64) -> String {
        match self {
            Self::English => format!("{count} skipped so far"),
            Self::SimplifiedChinese => format!("目前已跳过 {count} 项"),
        }
    }

    const fn omission_separator(self) -> &'static str {
        match self {
            Self::English => ", ",
            Self::SimplifiedChinese => "、",
        }
    }

    fn reason_count(self, reason: Reason, count: u64) -> String {
        let label = self.omission_reason_label(reason);
        match self {
            Self::English if reason == Reason::NameCollision => format!("{label} ({count} items)"),
            Self::English => format!("{label} ({count})"),
            Self::SimplifiedChinese => format!("{label} {count} 项"),
        }
    }

    pub fn source_omissions_summary(self, omissions: &SourceOmissions) -> OmissionSummary {
        let mut heading = self.omission_total(omissions.count);
        if let Some((reason, count)) = heading_count(omissions) {
            let _ = write!(heading, " · {}", self.reason_count(reason, count));
        }
        // Keep the next step ahead of long filenames and show it once per card.
        if omissions
            .preview()
            .iter()
            .any(|item| matches!(item.cause, Cause::NameCollision { .. }))
        {
            heading.push_str(match self {
                Self::English => " · Share again after making changes",
                Self::SimplifiedChinese => " · 修改后请新建分享",
            });
        }
        let examples = preview_groups(omissions)
            .map(|items| self.preview_label(items, omissions))
            .collect();
        let path_hint = omissions.has_path_limit().then_some(match self {
            Self::English => "Path limit · Share item or parent directly",
            Self::SimplifiedChinese => "路径受限，可单独分享该项或上级文件夹",
        });
        OmissionSummary {
            heading,
            examples,
            path_hint,
        }
    }

    fn preview_label(
        self,
        items: &[SourceOmission],
        omissions: &SourceOmissions,
    ) -> OmissionExample {
        let first = &items[0];
        if let Cause::NameCollision {
            members,
            conflict_kind,
        } = &first.cause
        {
            let name = display_name(first);
            return OmissionExample::Text(match members {
                CollisionMembers::Pair(_) => self.collision_example(&name, members, *conflict_kind),
                CollisionMembers::Group { count, .. } => match self {
                    Self::English => format!("Use distinct names for {count} items · “{name}”…"),
                    Self::SimplifiedChinese => {
                        format!("{count} 项名称冲突，请分别重命名 · “{name}”等")
                    }
                },
            });
        }
        let reason = first.cause.reason();
        let label = if let Some(&count) = omissions.reason_counts.get(&reason)
            && count_placement(omissions, reason, count) == CountPlacement::Example
        {
            Cow::Owned(self.reason_count(reason, count))
        } else {
            Cow::Borrowed(self.omission_reason_label(reason))
        };
        if needs_location(first) {
            return OmissionExample::Path {
                label: label.into_owned(),
                parent: preview_parent(first, omissions),
                name: leaf_name(first).into_owned(),
            };
        }
        let names = items
            .iter()
            .map(leaf_name)
            .collect::<Vec<_>>()
            .join(self.omission_separator());
        OmissionExample::Text(format!("{label} · {names}"))
    }

    pub fn source_omissions_details(self, omissions: &SourceOmissions) -> String {
        let mut text = self.omission_total(omissions.count);
        let mut counts: Vec<_> = omissions.reason_counts.iter().collect();
        counts.sort_by_key(|(_, n)| std::cmp::Reverse(**n));
        let mut prefix = " · ";
        for (&reason, &count) in counts {
            let _ = write!(text, "{prefix}{}", self.reason_count(reason, count));
            prefix = self.omission_separator();
        }
        for item in &omissions.examples {
            let name = display_name(item);
            let _ = match &item.cause {
                Cause::NameCollision {
                    members,
                    conflict_kind,
                } => write!(
                    text,
                    "\n{}",
                    self.collision_example(&name, members, *conflict_kind)
                ),
                cause => write!(
                    text,
                    "\n{} · {name}",
                    self.omission_reason_label(cause.reason())
                ),
            };
        }
        // Each listed collision covers the whole group, including unnamed members.
        let remaining = omissions.remaining_count;
        if remaining > 0 && !omissions.examples.is_empty() {
            match self {
                Self::English => {
                    let _ = write!(text, "\n{remaining} more not shown");
                }
                Self::SimplifiedChinese => {
                    let _ = write!(text, "\n其余 {remaining} 项未列出");
                }
            }
        }
        if omissions.has_path_limit() {
            text.push_str(match self {
                Self::English => "\nFor long or deep paths, share the item or its parent directly.",
                Self::SimplifiedChinese => {
                    "\n路径过长或层级过深时，可单独分享该项目或其上级文件夹。"
                }
            });
        }
        if omissions.has_source_repairs() {
            text.push_str(match self {
                Self::English => {
                    "\nAfter fixing the issue, create a new share to include skipped items. They won’t appear at the original link."
                }
                Self::SimplifiedChinese => {
                    "\n如需包含修复后的项目，请新建分享。原链接不会补上已跳过的项目。"
                }
            });
        }
        text
    }

    fn collision_example(
        self,
        name: &str,
        members: &CollisionMembers,
        kind: SiblingConflictKind,
    ) -> String {
        let (en, zh) = collision_reason(kind);
        match members {
            CollisionMembers::Pair(other) => {
                let other = sanitize_display_text(other);
                match self {
                    Self::English => {
                        format!("Rename “{name}” or “{other}” ({en})")
                    }
                    Self::SimplifiedChinese => {
                        format!("重命名“{name}”或“{other}”（{zh}）")
                    }
                }
            }
            CollisionMembers::Group {
                others: [second, third],
                count,
            } => {
                let second = sanitize_display_text(second);
                let third = sanitize_display_text(third);
                match self {
                    Self::English => format!(
                        "Give these {count} items distinct names ({en}). Examples include “{name}”, “{second}” and “{third}”"
                    ),
                    Self::SimplifiedChinese => format!(
                        "“{name}”、“{second}”、“{third}”等 {count} 项名称冲突（{zh}），请确保各项名称互不冲突"
                    ),
                }
            }
        }
    }

    pub(super) const fn omission_reason_label(self, reason: Reason) -> &'static str {
        let (en, zh) = match reason {
            Reason::AccessDenied => ("access denied", "无访问权限"),
            Reason::CloudPlaceholder => ("cloud-only", "仅存云端"),
            Reason::SymbolicLink => ("symbolic link", "符号链接"),
            Reason::ReparsePoint => ("reparse point", "重解析点"),
            Reason::SpecialFile => ("special file", "特殊文件"),
            Reason::UnrepresentableName => ("unsupported name", "名称不受支持"),
            Reason::NameCollision => ("name conflict", "名称冲突"),
            Reason::PathTooDeep => ("nested too deep", "目录层级过深"),
            Reason::PathTooLong => ("path too long", "路径过长"),
            Reason::NativePathTooLong => ("local path too long", "本地路径过长"),
            Reason::Unknown => ("unavailable", "暂不可用"),
        };
        match self {
            Self::English => en,
            Self::SimplifiedChinese => zh,
        }
    }
}
