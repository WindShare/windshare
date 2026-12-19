/// Multi-DPI icon sizes embedded in `windshare.exe` and the Windows installer.
pub const APP_ICO_SIZES: [u16; 10] = [16, 20, 24, 32, 40, 48, 64, 96, 128, 256];
/// Small frames use the simplified silhouette so eyes and contours stay sharp in taskbar/tray views.
pub const SYMBOL_MAX_SIDE: u16 = 32;

const ICO_MAX_SIDE: u16 = 256;
const ICO_HEADER_BYTES: u32 = 6;
const ICO_ENTRY_BYTES: u32 = 16;

/// Encodes PNG frames into a standard multi-resolution `.ico` container.
pub fn encode_ico(frames: &[(u16, Vec<u8>)]) -> Result<Vec<u8>, String> {
    if frames.is_empty() {
        return Err("ICO requires at least one frame".into());
    }
    let count = u16::try_from(frames.len()).map_err(|_| "too many ICO frames".to_owned())?;
    let mut offset = ICO_HEADER_BYTES
        .checked_add(ICO_ENTRY_BYTES * u32::from(count))
        .ok_or_else(|| "ICO header offset overflow".to_owned())?;
    let mut bytes = Vec::new();
    bytes.extend_from_slice(&[0, 0, 1, 0]);
    bytes.extend_from_slice(&count.to_le_bytes());
    for (side, png) in frames {
        if *side == 0 || *side > ICO_MAX_SIDE {
            return Err(format!("ICO side {side} is outside 1..={ICO_MAX_SIDE}"));
        }
        // ICO stores 256 px as zero in its one-byte width/height slots.
        let dimension = if *side == ICO_MAX_SIDE {
            0
        } else {
            u8::try_from(*side).map_err(|_| format!("ICO side {side} exceeds u8"))?
        };
        let length = u32::try_from(png.len()).map_err(|_| "ICO frame exceeds u32".to_owned())?;
        bytes.extend_from_slice(&[dimension, dimension, 0, 0, 1, 0, 32, 0]);
        bytes.extend_from_slice(&length.to_le_bytes());
        bytes.extend_from_slice(&offset.to_le_bytes());
        offset = offset
            .checked_add(length)
            .ok_or_else(|| "ICO data offset overflow".to_owned())?;
    }
    for (_, png) in frames {
        bytes.extend_from_slice(png);
    }
    Ok(bytes)
}
