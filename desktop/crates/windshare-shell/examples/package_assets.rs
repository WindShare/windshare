#[path = "../../windshare-desktop/windows_ico.rs"]
mod windows_ico;

use std::path::{Path, PathBuf};
use windows_ico::{APP_ICO_SIZES, SYMBOL_MAX_SIDE, encode_ico};

const PACKAGE_LOGO_SIZES: [u16; 3] = [44, 50, 150];
const APP_ICON_SIZES: [u16; 14] = [16, 20, 24, 30, 32, 36, 40, 48, 60, 64, 72, 80, 96, 256];
const SHELL_ICON_SIZES: [u16; 15] = [16, 20, 24, 28, 30, 32, 36, 40, 48, 60, 64, 72, 80, 96, 256];
const LINUX_SYMBOL_SIZES: [u16; 3] = [16, 24, 32];
const LINUX_LOGO_SIZES: [u16; 3] = [48, 128, 256];
const MACOS_ICONSET_ENTRIES: [(&str, u16, bool); 10] = [
    ("icon_16x16.png", 16, true),
    ("icon_16x16@2x.png", 32, true),
    ("icon_32x32.png", 32, true),
    ("icon_32x32@2x.png", 64, false),
    ("icon_128x128.png", 128, false),
    ("icon_128x128@2x.png", 256, false),
    ("icon_256x256.png", 256, false),
    ("icon_256x256@2x.png", 512, false),
    ("icon_512x512.png", 512, false),
    ("icon_512x512@2x.png", 1024, false),
];
const APP_ICON_FORMS: [&str; 3] = ["", "_altform-unplated", "_altform-lightunplated"];

const SPIRIT_MARK_SVG: &[u8] = include_bytes!("../../windshare-desktop/assets/spirit-mark.svg");
const SPIRIT_SYMBOL_SVG: &[u8] = include_bytes!("../../windshare-desktop/assets/spirit-symbol.svg");

fn main() -> anyhow::Result<()> {
    let mut args = std::env::args_os().skip(1);
    let mode = args.next().ok_or_else(|| {
        anyhow::anyhow!(
            "Expected --windows-classic <icon_dir>, --windows-sparse <icon_dir> <assets_dir>, --linux <app_id> <dir>, or --macos <iconset_dir>"
        )
    })?;
    if mode == "--linux" {
        let app_id = args
            .next()
            .and_then(|value| value.into_string().ok())
            .filter(|value| !value.is_empty())
            .ok_or_else(|| anyhow::anyhow!("Expected Linux app_id after --linux"))?;
        let directory = PathBuf::from(
            args.next()
                .ok_or_else(|| anyhow::anyhow!("Expected output directory after Linux app_id"))?,
        );
        return write_linux_icons(&directory, &app_id);
    }
    if mode == "--macos" {
        let directory = PathBuf::from(
            args.next()
                .ok_or_else(|| anyhow::anyhow!("Expected iconset directory after --macos"))?,
        );
        return write_macos_iconset(&directory);
    }
    let (icon_dir, assets_dir) = if mode == "--windows-classic" {
        let icon_dir =
            PathBuf::from(args.next().ok_or_else(|| {
                anyhow::anyhow!("Expected icon directory after --windows-classic")
            })?);
        (icon_dir, None)
    } else if mode == "--windows-sparse" {
        let icon_dir =
            PathBuf::from(args.next().ok_or_else(|| {
                anyhow::anyhow!("Expected icon directory after --windows-sparse")
            })?);
        let assets_dir =
            PathBuf::from(args.next().ok_or_else(|| {
                anyhow::anyhow!("Expected assets directory after icon directory")
            })?);
        (icon_dir, Some(assets_dir))
    } else {
        anyhow::bail!(
            "Unknown package_assets mode {}; expected --windows-classic, --windows-sparse, --linux, or --macos",
            mode.display()
        );
    };
    std::fs::create_dir_all(&icon_dir)?;
    let tree = resvg::usvg::Tree::from_data(SPIRIT_MARK_SVG, &resvg::usvg::Options::default())?;
    let symbol = resvg::usvg::Tree::from_data(SPIRIT_SYMBOL_SVG, &resvg::usvg::Options::default())?;
    if let Some(assets_dir) = assets_dir {
        std::fs::create_dir_all(&assets_dir)?;
        for side in PACKAGE_LOGO_SIZES {
            std::fs::write(
                assets_dir.join(format!("logo-{side}.png")),
                render_png(&tree, side)?,
            )?;
        }
        // A transparent base PNG alone still gets a system backplate. Start and the
        // taskbar need explicit unplated candidates for both light and dark themes.
        for side in APP_ICON_SIZES {
            let png = render_png(&tree, side)?;
            for form in APP_ICON_FORMS {
                std::fs::write(
                    assets_dir.join(format!("logo-44.targetsize-{side}{form}.png")),
                    &png,
                )?;
            }
        }
    }
    // Explorer needs the same simple silhouette at every DPI, independently of
    // the larger mascot artwork used by Start and the taskbar.
    write_icon(&icon_dir.join("windshare.ico"), &symbol)?;
    // Installer icon combines the crisp small silhouette with the full mascot at >=40px.
    write_app_icon(&icon_dir.join("windshare-app.ico"), &symbol, &tree)?;
    Ok(())
}

fn write_linux_icons(directory: &Path, app_id: &str) -> anyhow::Result<()> {
    let mark = resvg::usvg::Tree::from_data(SPIRIT_MARK_SVG, &resvg::usvg::Options::default())?;
    let symbol = resvg::usvg::Tree::from_data(SPIRIT_SYMBOL_SVG, &resvg::usvg::Options::default())?;
    for side in LINUX_SYMBOL_SIZES {
        let dir = directory.join(format!("hicolor/{side}x{side}/apps"));
        std::fs::create_dir_all(&dir)?;
        std::fs::write(
            dir.join(format!("{app_id}.png")),
            render_png(&symbol, side)?,
        )?;
    }
    for side in LINUX_LOGO_SIZES {
        let dir = directory.join(format!("hicolor/{side}x{side}/apps"));
        std::fs::create_dir_all(&dir)?;
        std::fs::write(dir.join(format!("{app_id}.png")), render_png(&mark, side)?)?;
    }
    let scalable = directory.join("hicolor/scalable/apps");
    std::fs::create_dir_all(&scalable)?;
    std::fs::write(scalable.join(format!("{app_id}.svg")), SPIRIT_MARK_SVG)?;
    Ok(())
}

fn write_macos_iconset(directory: &Path) -> anyhow::Result<()> {
    let mark = resvg::usvg::Tree::from_data(SPIRIT_MARK_SVG, &resvg::usvg::Options::default())?;
    let symbol = resvg::usvg::Tree::from_data(SPIRIT_SYMBOL_SVG, &resvg::usvg::Options::default())?;
    std::fs::create_dir_all(directory)?;
    for (filename, side, use_symbol) in MACOS_ICONSET_ENTRIES {
        let tree = if use_symbol { &symbol } else { &mark };
        std::fs::write(directory.join(filename), render_png(tree, side)?)?;
    }
    Ok(())
}

fn render_png(tree: &resvg::usvg::Tree, side: u16) -> anyhow::Result<Vec<u8>> {
    let mut pixmap = resvg::tiny_skia::Pixmap::new(u32::from(side), u32::from(side))
        .ok_or_else(|| anyhow::anyhow!("Invalid asset size"))?;
    let scale = f32::from(side) / tree.size().width();
    resvg::render(
        tree,
        resvg::tiny_skia::Transform::from_scale(scale, scale),
        &mut pixmap.as_mut(),
    );
    Ok(pixmap.encode_png()?)
}

fn write_icon(path: &Path, tree: &resvg::usvg::Tree) -> anyhow::Result<()> {
    // Native-size frames avoid Explorer resampling a single large raster at
    // fractional display scales, where eyes and wind tips lose their definition.
    let frames = SHELL_ICON_SIZES
        .into_iter()
        .map(|side| Ok((side, render_png(tree, side)?)))
        .collect::<anyhow::Result<Vec<_>>>()?;
    let bytes = encode_ico(&frames).map_err(anyhow::Error::msg)?;
    std::fs::write(path, bytes)?;
    Ok(())
}

fn write_app_icon(
    path: &Path,
    symbol: &resvg::usvg::Tree,
    mark: &resvg::usvg::Tree,
) -> anyhow::Result<()> {
    let frames = APP_ICO_SIZES
        .into_iter()
        .map(|side| {
            let tree = if side <= SYMBOL_MAX_SIDE {
                symbol
            } else {
                mark
            };
            Ok((side, render_png(tree, side)?))
        })
        .collect::<anyhow::Result<Vec<_>>>()?;
    let bytes = encode_ico(&frames).map_err(anyhow::Error::msg)?;
    std::fs::write(path, bytes)?;
    Ok(())
}
