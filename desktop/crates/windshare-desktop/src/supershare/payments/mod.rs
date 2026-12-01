mod artwork;
mod code;
mod view;

use crate::localization::{Language, Text};

const EVM_ADDRESS: &str = "0x5eebb308017317b059b11b00aa90ad2a21feb256";
pub const ALIPAY_URL: &str = "https://qr.alipay.com/2m614178yyitwgkawcrycfc";
pub const KOFI_URL: &str = "https://ko-fi.com/windshare";
pub const KOFI_DISPLAY_URL: &str = "ko-fi.com/windshare";

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum Coin {
    Btc,
    Eth,
    #[default]
    UsdtTrc20,
    Sol,
    Sui,
    Bch,
    Bnb,
}

pub struct Wallet {
    pub name: &'static str,
    pub network: &'static str,
    pub address: &'static str,
}

impl Coin {
    pub const ALL: [Self; 7] = [
        Self::Btc,
        Self::Eth,
        Self::UsdtTrc20,
        Self::Sol,
        Self::Sui,
        Self::Bch,
        Self::Bnb,
    ];

    pub const fn ticker(self) -> &'static str {
        match self {
            Self::Btc => "BTC",
            Self::Eth => "ETH",
            Self::UsdtTrc20 => "USDT",
            Self::Sol => "SOL",
            Self::Sui => "SUI",
            Self::Bch => "BCH",
            Self::Bnb => "BNB",
        }
    }

    pub const fn code(self) -> &'static str {
        match self {
            Self::Btc => "btc",
            Self::Eth => "eth",
            Self::UsdtTrc20 => "usdt_trc20",
            Self::Sol => "sol",
            Self::Sui => "sui",
            Self::Bch => "bch",
            Self::Bnb => "bnb",
        }
    }

    pub fn parse(value: &str) -> Option<Self> {
        Self::ALL.into_iter().find(|coin| coin.code() == value)
    }

    pub const fn wallet(self) -> Wallet {
        let (name, network, address) = match self {
            Self::Btc => (
                "Bitcoin",
                "Bitcoin",
                "bc1p8f5ar05p08e3ut8k6r25v0tu5tewq4qw7mnx87w34m9fzpkqpc7saq3aeh",
            ),
            Self::Eth => ("Ethereum", "Ethereum", EVM_ADDRESS),
            Self::UsdtTrc20 => (
                "Tether",
                "TRON · TRC20",
                "THJzAL1ZQuVrn5cGPaecCnp7PfTr9Eh4mm",
            ),
            Self::Sol => (
                "Solana",
                "Solana",
                "A5ZvjhS8rbajgEoZ5MPMeFKbMVBjTngJE2KDqSFd8YZU",
            ),
            Self::Sui => (
                "Sui",
                "Sui",
                "0x21c41c0a31ea5a30a3e7644d045c7f565fb8478efded149e0da0bc1516410539",
            ),
            Self::Bch => (
                "Bitcoin Cash",
                "Bitcoin Cash",
                "qzxgwva627638dwk42wcc99ef89am2jnzvr3nfa9m2",
            ),
            Self::Bnb => ("BNB", "BNB Smart Chain · BEP20", EVM_ADDRESS),
        };
        Wallet {
            name,
            network,
            address,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Payment {
    Alipay,
    WeChat,
    Kofi,
    Crypto(Coin),
}

impl Payment {
    pub const fn default_for(language: Language) -> Self {
        match language {
            Language::SimplifiedChinese => Self::Alipay,
            Language::English => Self::Kofi,
        }
    }

    pub const fn label(self, language: Language) -> &'static str {
        match self {
            Self::Alipay => language.text(Text::SuperAlipay),
            Self::WeChat => language.text(Text::SuperWeChat),
            Self::Kofi => "Ko-fi",
            Self::Crypto(_) => language.text(Text::SuperCrypto),
        }
    }

    pub fn code(self) -> String {
        match self {
            Self::Alipay => "alipay".to_owned(),
            Self::WeChat => "wechat".to_owned(),
            Self::Kofi => "kofi".to_owned(),
            Self::Crypto(coin) => format!("crypto:{}", coin.code()),
        }
    }

    pub fn parse(value: &str) -> Option<Self> {
        match value {
            "alipay" => Some(Self::Alipay),
            "wechat" => Some(Self::WeChat),
            "kofi" => Some(Self::Kofi),
            _ => value
                .strip_prefix("crypto:")
                .and_then(Coin::parse)
                .map(Self::Crypto),
        }
    }
}

#[cfg(test)]
#[path = "payments_tests.rs"]
mod tests;
