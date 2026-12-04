use super::*;
use std::time::Duration;

fn english(seconds: u64) -> String {
    ShareAge::describe_elapsed(Duration::from_secs(seconds), Language::English)
}

#[test]
fn share_age_uses_the_largest_whole_unit() {
    assert_eq!(english(59), "just now");
    assert_eq!(english(60), "1 minute ago");
    assert_eq!(english(59 * 60 + 59), "59 minutes ago");
    assert_eq!(english(60 * 60), "1 hour ago");
    assert_eq!(english(23 * 3600 + 3599), "23 hours ago");
    assert_eq!(english(24 * 3600), "1 day ago");
    assert_eq!(english(3 * 24 * 3600), "3 days ago");
}

#[test]
fn share_age_is_localized_for_hours_and_days() {
    let chinese = |seconds| {
        ShareAge::describe_elapsed(Duration::from_secs(seconds), Language::SimplifiedChinese)
    };
    assert_eq!(chinese(60), "1 分钟前");
    assert_eq!(chinese(3600), "1 小时前");
    assert_eq!(chinese(2 * 3600), "2 小时前");
    assert_eq!(chinese(2 * 24 * 3600), "2 天前");
}

#[test]
fn share_age_saturates_for_huge_durations_without_panicking() {
    for language in [Language::English, Language::SimplifiedChinese] {
        let max_secs = ShareAge::describe_elapsed(Duration::from_secs(u64::MAX), language);
        let max = ShareAge::describe_elapsed(Duration::MAX, language);
        assert!(!max_secs.is_empty());
        assert_eq!(max_secs, max);
    }
}
