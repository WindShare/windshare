use super::{Coin, Payment};
use gpui::{Div, div, point, prelude::*, px, size};
use std::sync::LazyLock;
use windshare_ui::{Icon, Theme, VectorArtwork, icon};

#[derive(Clone, Copy, Debug)]
enum Mark {
    Alipay,
    WeChat,
    Kofi,
    Binance,
    Bitcoin,
    Ethereum,
    Tether,
    Solana,
    Sui,
    BitcoinCash,
}

impl Mark {
    const ALL: [Self; 10] = [
        Self::Alipay,
        Self::WeChat,
        Self::Kofi,
        Self::Binance,
        Self::Bitcoin,
        Self::Ethereum,
        Self::Tether,
        Self::Solana,
        Self::Sui,
        Self::BitcoinCash,
    ];

    const fn svg(self) -> &'static [u8] {
        match self {
            Self::Alipay => include_bytes!("../../../assets/payments/icons/alipay.svg"),
            Self::WeChat => include_bytes!("../../../assets/payments/icons/wechat.svg"),
            Self::Kofi => include_bytes!("../../../assets/payments/icons/kofi.svg"),
            Self::Binance => include_bytes!("../../../assets/payments/icons/binance.svg"),
            Self::Bitcoin => include_bytes!("../../../assets/payments/icons/bitcoin.svg"),
            Self::Ethereum => include_bytes!("../../../assets/payments/icons/ethereum.svg"),
            Self::Tether => include_bytes!("../../../assets/payments/icons/tether.svg"),
            Self::Solana => include_bytes!("../../../assets/payments/icons/solana.svg"),
            Self::Sui => include_bytes!("../../../assets/payments/icons/sui.svg"),
            Self::BitcoinCash => include_bytes!("../../../assets/payments/icons/bitcoincash.svg"),
        }
    }
}

pub(super) fn decode_marks() -> gpui::Result<[VectorArtwork; Mark::ALL.len()]> {
    let mut decoded = Vec::with_capacity(Mark::ALL.len());
    for mark in Mark::ALL {
        debug_assert_eq!(mark as usize, decoded.len());
        let artwork = VectorArtwork::from_svg(mark.svg())
            .map_err(|error| error.context(format!("invalid bundled payment mark {mark:?}")))?;
        decoded.push(artwork);
    }
    Ok(decoded
        .try_into()
        .unwrap_or_else(|_| unreachable!("decoded length matches Mark::ALL")))
}

static MARKS: LazyLock<[VectorArtwork; Mark::ALL.len()]> =
    LazyLock::new(|| decode_marks().expect("bundled payment marks must be valid"));

fn mark(mark: Mark, side: f32) -> Div {
    div()
        .relative()
        .size(px(side))
        .flex_shrink_0()
        .child(MARKS[mark as usize].sprite(
            size(px(side), px(side)),
            point(px(side / 2.), px(side / 2.)),
        ))
}

pub(super) fn coin(coin: Coin, side: f32) -> Div {
    mark(
        match coin {
            Coin::Btc => Mark::Bitcoin,
            Coin::Eth => Mark::Ethereum,
            Coin::UsdtTrc20 => Mark::Tether,
            Coin::Sol => Mark::Solana,
            Coin::Sui => Mark::Sui,
            Coin::Bch => Mark::BitcoinCash,
            Coin::Bnb => Mark::Binance,
        },
        side,
    )
}

pub(super) fn payment(payment: Payment, theme: Theme, side: f32) -> Div {
    match payment {
        Payment::Alipay => mark(Mark::Alipay, side),
        Payment::WeChat => mark(Mark::WeChat, side),
        Payment::Kofi => mark(Mark::Kofi, side),
        Payment::Crypto(_) => div()
            .size(px(side))
            .flex_shrink_0()
            .child(icon(Icon::Grid, side).text_color(theme.accent_text())),
    }
}
