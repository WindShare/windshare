use super::{
    Language,
    display_text::{sanitize_display_text, sanitize_invalid_catalog_name},
};
use std::{borrow::Cow, fmt::Write as _};
use windshare_host::{
    CollisionMembers, SiblingConflictKind, SourceOmission, SourceOmissionCause as Cause,
    SourceOmissions,
};

impl Language {
    pub fn source_omissions_notice(self, omissions: &SourceOmissions) -> String {
        let count = omissions.count;
        let mut notice = match self {
            Self::English => format!(
                "{count} {} skipped so far",
                if count == 1 { "item" } else { "items" }
            ),
            Self::SimplifiedChinese => format!("目前已跳过 {count} 项"),
        };
        let separator = match self {
            Self::English => ", ",
            Self::SimplifiedChinese => "、",
        };
        // Keep the scale of each cause visible before long names can get clipped.
        let breakdown = omissions.remaining_count > 0 && omissions.reason_counts.len() > 1;
        if breakdown {
            let mut counts: Vec<_> = omissions.reason_counts.iter().collect();
            counts.sort_by_key(|(_, n)| std::cmp::Reverse(**n));
            let mut prefix = " · ";
            for (reason, n) in counts {
                let label = self.omission_reason_label(reason);
                match self {
                    Self::English => {
                        let _ = write!(notice, "{prefix}{label} ({n})");
                    }
                    Self::SimplifiedChinese => {
                        let _ = write!(notice, "{prefix}{label} {n} 项");
                    }
                }
                prefix = separator;
            }
        }
        if !omissions.preview.is_empty() {
            let examples: Vec<_> = omissions
                .preview
                .iter()
                .map(|item| self.omission_example(item))
                .collect();
            notice.push_str(match (breakdown, self) {
                (true, Self::English) => ". Examples include ",
                (true, Self::SimplifiedChinese) => "。例如",
                (false, _) => " · ",
            });
            notice.push_str(&examples.join(separator));
            let remaining = omissions.remaining_count;
            if remaining > 0 && !breakdown {
                match self {
                    Self::English => {
                        let _ = write!(notice, ", +{remaining} more");
                    }
                    Self::SimplifiedChinese => {
                        let _ = write!(notice, "，另有 {remaining} 项");
                    }
                }
            }
        }
        if omissions.preview.iter().any(|item| {
            matches!(
                item.cause,
                Cause::PathTooDeep | Cause::PathTooLong | Cause::NativePathTooLong
            )
        }) {
            notice.push_str(match self {
                Self::English => ". For long or deep paths, share the item or its parent directly.",
                Self::SimplifiedChinese => {
                    "。路径过长或层级过深时，可单独分享该项目或其上级文件夹。"
                }
            });
        }
        notice
    }

    fn omission_example(self, example: &SourceOmission) -> String {
        let mut name = if matches!(example.cause, Cause::UnrepresentableName) {
            sanitize_invalid_catalog_name(&example.name)
        } else {
            sanitize_display_text(&example.name)
        };
        if !example.parent_hint.is_empty() {
            let parent = sanitize_display_text(&example.parent_hint);
            name = Cow::Owned(format!("{parent}/{name}"));
        }
        let reason = match &example.cause {
            Cause::NameCollision {
                members,
                conflict_kind,
            } => {
                return self.collision_example(&name, members, *conflict_kind);
            }
            Cause::AccessDenied => "access_denied",
            Cause::CloudPlaceholder => "cloud_placeholder",
            Cause::SymbolicLink => "symbolic_link",
            Cause::ReparsePoint => "reparse_point",
            Cause::SpecialFile => "special_file",
            Cause::UnrepresentableName => "unrepresentable_name",
            Cause::PathTooDeep => "path_too_deep",
            Cause::PathTooLong => "path_too_long",
            Cause::NativePathTooLong => "native_path_too_long",
            Cause::Unknown => "unknown",
        };
        let label = self.omission_reason_label(reason);
        match self {
            Self::English => format!("{name} ({label})"),
            Self::SimplifiedChinese => format!("{name}（{label}）"),
        }
    }

    fn collision_example(
        self,
        name: &str,
        members: &CollisionMembers,
        kind: SiblingConflictKind,
    ) -> String {
        use SiblingConflictKind::{CaseFold, Duplicate, Mixed, Normalization};
        let (en, zh) = match kind {
            CaseFold => ("ignoring case", "忽略大小写后重名"),
            Normalization => ("different Unicode forms", "Unicode 写法不同"),
            Duplicate => ("duplicate name", "名称重复"),
            Mixed => (
                "ignoring case and Unicode form",
                "忽略大小写和 Unicode 写法后重名",
            ),
        };
        match members {
            CollisionMembers::Pair(other) => {
                let other = sanitize_display_text(other);
                match self {
                    Self::English => {
                        format!("“{name}” and “{other}” conflict ({en}). Rename one item")
                    }
                    Self::SimplifiedChinese => {
                        format!("“{name}”与“{other}”名称冲突（{zh}），请重命名其中一项")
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
                        "{count} names conflict ({en}), including “{name}”, “{second}” and “{third}”. Give each item a distinct name"
                    ),
                    Self::SimplifiedChinese => format!(
                        "“{name}”、“{second}”、“{third}”等 {count} 项名称冲突（{zh}），请确保各项名称互不冲突"
                    ),
                }
            }
        }
    }

    pub(super) fn omission_reason_label(self, reason: &str) -> &'static str {
        let (en, zh) = match reason {
            "access_denied" => ("access denied", "无访问权限"),
            "cloud_placeholder" => ("cloud-only", "仅存云端"),
            "symbolic_link" => ("symbolic link", "符号链接"),
            "reparse_point" => ("reparse point", "重解析点"),
            "special_file" => ("special file", "特殊文件"),
            "unrepresentable_name" => ("unsupported name", "名称不受支持"),
            "name_collision" => ("name conflict", "名称冲突"),
            "path_too_deep" => ("nested too deep", "目录层级过深"),
            "path_too_long" => ("path too long", "路径过长"),
            "native_path_too_long" => ("local path too long", "本地路径过长"),
            _ => ("unavailable", "暂不可用"),
        };
        match self {
            Self::English => en,
            Self::SimplifiedChinese => zh,
        }
    }
}
