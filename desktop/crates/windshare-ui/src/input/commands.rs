use super::{
    Input, InputEvent,
    navigation::{Direction, MoveUnit},
    paint::ScrollRequest,
    purpose::Purpose,
};
use gpui::{ClipboardItem, Context, EntityInputHandler, KeyDownEvent, Keystroke, Window};

#[derive(PartialEq, Eq)]
enum Command {
    SelectAll,
    Copy,
    Cut,
    Paste,
    Move {
        direction: Direction,
        unit: MoveUnit,
        extend: bool,
    },
    Delete(Direction, MoveUnit),
    Submit,
}

fn command(key: &Keystroke) -> Option<Command> {
    let modifiers = key.modifiers;
    let plain = !modifiers.control && !modifiers.alt && !modifiers.platform;
    // AltGr may arrive as Ctrl+Alt. Ctrl+Shift+V can use the same plain text path as Ctrl+V.
    if (modifiers.control || modifiers.platform) && !modifiers.alt {
        match key.key.as_str() {
            "v" => return Some(Command::Paste),
            "a" if !modifiers.shift => return Some(Command::SelectAll),
            "c" if !modifiers.shift => return Some(Command::Copy),
            "x" if !modifiers.shift => return Some(Command::Cut),
            _ => {}
        }
    }

    let extend = modifiers.shift;
    let direction = match key.key.as_str() {
        "enter" if plain && !extend => return Some(Command::Submit),
        "home" | "end" if !modifiers.alt => {
            let direction = if key.key == "home" {
                Direction::Backward
            } else {
                Direction::Forward
            };
            return Some(Command::Move {
                direction,
                unit: MoveUnit::Line,
                extend,
            });
        }
        "left" | "backspace" => Direction::Backward,
        "right" | "delete" => Direction::Forward,
        _ => return None,
    };
    let unit = match (modifiers.control, modifiers.alt, modifiers.platform) {
        (false, false, false) => MoveUnit::Grapheme,
        (true, false, false) if !cfg!(target_os = "macos") => MoveUnit::Word,
        (false, true, false) if cfg!(target_os = "macos") => MoveUnit::Word,
        (false, false, true) if cfg!(target_os = "macos") => MoveUnit::Line,
        _ => return None,
    };
    if matches!(key.key.as_str(), "backspace" | "delete") {
        Some(Command::Delete(direction, unit))
    } else {
        Some(Command::Move {
            direction,
            unit,
            extend,
        })
    }
}

impl Input {
    pub(super) fn key(
        &mut self,
        event: &KeyDownEvent,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.disabled {
            return;
        }
        let Some(command) = command(&event.keystroke) else {
            return;
        };
        if command == Command::Submit && self.buffer.marked().is_some() {
            return;
        }
        cx.stop_propagation();
        if matches!(command, Command::SelectAll | Command::Move { .. }) {
            self.finish_composition(window, cx);
        }
        let selection = self.buffer.selection();
        match command {
            Command::Submit => cx.emit(InputEvent::Submit),
            Command::SelectAll => {
                self.buffer.select_all();
                self.selection_changed(ScrollRequest::RevealContext, window, cx);
            }
            Command::Copy | Command::Cut => {
                if !selection.is_empty() && self.purpose == Purpose::Text {
                    cx.write_to_clipboard(ClipboardItem::new_string(
                        self.editing_text()[selection.clone()].into(),
                    ));
                    if command == Command::Cut {
                        self.replace(selection, "", window, cx);
                    }
                }
            }
            Command::Paste => {
                if let Some(item) = cx.read_from_clipboard() {
                    self.paste(item, window, cx);
                }
            }
            Command::Move {
                direction,
                unit,
                extend,
            } => {
                let target = if unit == MoveUnit::Grapheme && !extend && !selection.is_empty() {
                    match direction {
                        Direction::Backward => selection.start,
                        Direction::Forward => selection.end,
                    }
                } else {
                    self.boundary(direction, unit)
                };
                self.buffer.move_cursor(target, extend);
                self.selection_changed(ScrollRequest::RevealContext, window, cx);
            }
            Command::Delete(direction, unit) => {
                let range = if selection.is_empty() {
                    let boundary = self.boundary(direction, unit);
                    let cursor = self.buffer.cursor();
                    boundary.min(cursor)..boundary.max(cursor)
                } else {
                    selection
                };
                if !range.is_empty() {
                    self.replace(range, "", window, cx);
                }
            }
        }
    }
}
