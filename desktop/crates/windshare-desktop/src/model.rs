mod share;
pub use share::{ConfigurationRecovery, Share, ShareError, ShareSource, ShareState, StartupWait};

use crate::localization::{Language, LanguageChoice, Text, format_byte_progress, format_bytes};
use crate::sharing::{LinkKind, SharePublication};
use std::time::{Duration, SystemTime};
use windshare_ui::{Icon, Tone};

const PREVIEW_MIB: u64 = 1024 * 1024;
const PREVIEW_GIB: u64 = 1024 * PREVIEW_MIB;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Page {
    Share,
    Receive,
    Shares,
    Transfers,
    Settings,
    Components,
    SuperShare,
}
impl Page {
    pub const fn title(self, language: Language) -> &'static str {
        match self {
            Self::Share => language.text(Text::ShareTitle),
            Self::Receive => language.text(Text::ReceiveTitle),
            Self::Shares => language.text(Text::SharesTitle),
            Self::Transfers => language.text(Text::TransfersTitle),
            Self::Settings => language.text(Text::SettingsTitle),
            Self::Components => language.text(Text::ComponentsTitle),
            Self::SuperShare => "SuperShare",
        }
    }
    pub const fn subtitle(self, language: Language) -> &'static str {
        match self {
            Self::Share => language.text(Text::ShareSubtitle),
            Self::Receive => language.text(Text::ReceiveSubtitle),
            Self::Shares => language.text(Text::SharesSubtitle),
            Self::Transfers => language.text(Text::TransfersSubtitle),
            Self::Settings => language.text(Text::SettingsSubtitle),
            Self::Components => language.text(Text::ComponentsSubtitle),
            Self::SuperShare => "",
        }
    }
}
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum SettingsSection {
    #[default]
    General,
    Network,
    Account,
    Diagnostics,
}
impl SettingsSection {
    pub const fn title(self, language: Language) -> &'static str {
        match self {
            Self::General => language.text(Text::SettingsGeneral),
            Self::Network => language.text(Text::SettingsNetwork),
            Self::Account => language.text(Text::SettingsAccount),
            Self::Diagnostics => language.text(Text::Diagnostics),
        }
    }
    pub const fn icon(self) -> Icon {
        match self {
            Self::General => Icon::Sliders,
            Self::Network => Icon::Globe,
            Self::Account => Icon::User,
            Self::Diagnostics => Icon::Activity,
        }
    }
}
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Filter {
    All,
    Live,
    Finished,
}
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum TransferState {
    Running,
    Paused,
    Complete,
}
#[derive(Clone)]
pub struct Transfer {
    pub symbol: Icon,
    pub rate_bytes_per_second: u64,
    pub remaining_seconds: u32,
    pub name: &'static str,
    pub peer: TransferPeer,
    pub completed_bytes: u64,
    pub total_bytes: u64,
    pub progress: f32,
    pub tone: Tone,
    pub state: TransferState,
}
#[derive(Clone)]
pub enum Overlay {
    Detail(usize),
    ShareQr(usize),
    About,
    SharingSetup(
        SharingSetupTarget,
        gpui::Entity<crate::network::SetupDialog>,
    ),
    Account(gpui::Entity<crate::account::AccountDialog>),
    ReceivePreview,
}

impl std::fmt::Debug for Overlay {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Detail(id) => formatter.debug_tuple("Detail").field(id).finish(),
            Self::ShareQr(id) => formatter.debug_tuple("ShareQr").field(id).finish(),
            Self::About => formatter.write_str("About"),
            Self::SharingSetup(target, _) => {
                formatter.debug_tuple("SharingSetup").field(target).finish()
            }
            Self::Account(_) => formatter.write_str("Account"),
            Self::ReceivePreview => formatter.write_str("ReceivePreview"),
        }
    }
}

#[derive(Clone, Copy, Debug)]
pub enum SharingSetupTarget {
    Defaults,
    RecoverShare(usize),
    SwitchRelay(usize),
}

impl SharingSetupTarget {
    pub const fn share_id(self) -> Option<usize> {
        match self {
            Self::Defaults => None,
            Self::RecoverShare(id) | Self::SwitchRelay(id) => Some(id),
        }
    }
}

#[derive(Clone, Copy, Debug)]
pub enum Action {
    Navigate(Page),
    Filter(Filter),
    TransferFilter(crate::transfers::TransferFilter),
    ViewDownloadResults,
    ClearCompletedTransfers,
    NewShare,
    SelectFiles,
    SelectFolder,
    Receive,
    DemoLink,
    OpenPreview,
    RetryReceiveSession,
    SwitchPickupEntry,
    PasteLink,
    PasteKey,
    SavePreview,
    ResetReceive,
    Detail(usize),
    CopyLink(usize, LinkKind),
    ToggleLink(usize),
    SetBrowserTrace(bool),
    SetSenderTrace(bool),
    OpenLogs,
    EnlargeQr(usize),
    StopShare(usize),
    ToggleIdleChoices(usize),
    ExtendIdle(usize, u8),
    ShareAgain(usize),
    ConfigureShare(usize),
    ChooseShareRelays(usize),
    OpenAccount(crate::account::AccountEntry),
    ReloadAccountSelection,
    DismissCommunityNotice,
    SettingsSection(SettingsSection),
    ResumeShare(usize),
    UseSavedSettings(usize),
    ToggleTransfer(usize),
    ToggleGrid,
    Close,
    About,
    SetAutomaticChecks(crate::release::Automatic),
    SetNotifications(crate::preferences::NotificationsPreference),
    TogglePreviewTransferDetails,
    SetLanguage(LanguageChoice),
    SetAppearance(windshare_ui::ThemePreference),
    SetShareAnimation(crate::motion::ShareAnimation),
    ChooseSaveDirectory,
    ResetSaveDirectory,
    RetrySaveDirectory,
    OpenDownloadDirectory,
    SetReceiveConnectivity(crate::preferences::ReceiveConnectivityPreference),
    Toast(Text),
}
pub fn demo_shares() -> Vec<Share> {
    vec![
        Share {
            id: 1,
            source: ShareSource::Preview,
            name: "品牌设计素材".into(),
            contents: ShareContents::Files(24),
            size: Some(format_bytes(128 * PREVIEW_MIB)),
            age: ShareAge::JUST_NOW,
            tone: Tone::Lavender,
            symbol: Icon::Folder,
            omissions: None,
            state: ShareState::Live {
                publication: SharePublication::preview(1),
                relay_status: None,
                idle: Some(crate::sharing::PREVIEW_IDLE),
            },
        },
        Share {
            id: 2,
            source: ShareSource::Preview,
            name: "京都的周末".into(),
            contents: ShareContents::Photos(86),
            size: Some(format_bytes(14 * PREVIEW_GIB / 10)),
            age: ShareAge::Elapsed(Duration::from_mins(12)),
            tone: Tone::Peach,
            symbol: Icon::Image,
            omissions: None,
            state: ShareState::Live {
                publication: SharePublication::preview(2),
                relay_status: None,
                idle: Some(crate::sharing::PREVIEW_IDLE),
            },
        },
        Share {
            id: 3,
            source: ShareSource::Preview,
            name: "周日的慢节奏".into(),
            contents: ShareContents::Tracks(12),
            size: Some(format_bytes(84 * PREVIEW_MIB)),
            age: ShareAge::Yesterday,
            tone: Tone::Blue,
            symbol: Icon::Music,
            omissions: None,
            state: ShareState::Stopped {
                error: None,
                reason: windshare_host::StopReason::ShareStopped,
            },
        },
    ]
}
pub fn demo_transfers() -> Vec<Transfer> {
    vec![
        Transfer {
            name: "Studio assets.zip",
            symbol: Icon::File,
            rate_bytes_per_second: 26_004_685,
            remaining_seconds: 16,
            peer: TransferPeer::From("Alex"),
            completed_bytes: 842 * PREVIEW_MIB,
            total_bytes: 12 * PREVIEW_GIB / 10,
            progress: 0.68,
            tone: Tone::Mint,
            state: TransferState::Running,
        },
        Transfer {
            name: "Moodboard collection",
            symbol: Icon::Folder,
            rate_bytes_per_second: 13_002_342,
            remaining_seconds: 13,
            peer: TransferPeer::To("Jamie"),
            completed_bytes: 86 * PREVIEW_MIB,
            total_bytes: 248 * PREVIEW_MIB,
            progress: 0.35,
            tone: Tone::Lavender,
            state: TransferState::Running,
        },
        Transfer {
            name: "Summer sketches.pdf",
            symbol: Icon::File,
            rate_bytes_per_second: 0,
            remaining_seconds: 0,
            peer: TransferPeer::From("Sam"),
            completed_bytes: 18 * PREVIEW_MIB,
            total_bytes: 18 * PREVIEW_MIB,
            progress: 1.,
            tone: Tone::Peach,
            state: TransferState::Complete,
        },
    ]
}

#[derive(Clone, Copy)]
pub enum ShareContents {
    Selected(usize),
    Files(usize),
    FoldersAndFiles { folders: usize, files: usize },
    Photos(usize),
    Tracks(usize),
}
impl ShareContents {
    pub fn description(self, language: Language) -> String {
        match self {
            Self::Selected(count) => match language {
                Language::English => format!(
                    "{count} selected {}",
                    if count == 1 { "item" } else { "items" }
                ),
                Language::SimplifiedChinese => format!("已选择 {count} 项"),
            },
            Self::Files(count) => language.files(count),
            Self::FoldersAndFiles { folders, files } => language.folders_and_files(folders, files),
            Self::Photos(count) => language.photos(count),
            Self::Tracks(count) => language.tracks(count),
        }
    }
}
#[derive(Clone, Copy)]
pub enum ShareAge {
    CreatedAt(SystemTime),
    Elapsed(Duration),
    Yesterday,
}
impl ShareAge {
    pub const JUST_NOW: Self = Self::Elapsed(Duration::ZERO);

    pub fn description(self, language: Language) -> String {
        self.description_at(SystemTime::now(), language)
    }

    fn description_at(self, now: SystemTime, language: Language) -> String {
        match self {
            Self::CreatedAt(at) => {
                language.relative_age(now.duration_since(at).unwrap_or_default())
            }
            Self::Elapsed(elapsed) => language.relative_age(elapsed),
            Self::Yesterday => language.text(Text::Yesterday).to_owned(),
        }
    }
}
#[derive(Clone, Copy)]
pub enum TransferPeer {
    From(&'static str),
    To(&'static str),
}
impl Transfer {
    fn size_detail(&self) -> String {
        if self.state == TransferState::Complete {
            format_bytes(self.total_bytes)
        } else {
            format_byte_progress(self.completed_bytes, self.total_bytes)
        }
    }

    pub fn detail(&self, language: Language) -> String {
        let size_detail = self.size_detail();
        match self.peer {
            TransferPeer::From(name) => language.received_from(name, &size_detail),
            TransferPeer::To(name) => language.sent_to(name, &size_detail),
        }
    }
}
