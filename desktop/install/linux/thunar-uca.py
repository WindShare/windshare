#!/usr/bin/env python3
"""Safely installs or removes WindShare's custom action in XFCE Thunar uca.xml."""

import os
import shlex
import sys
import tempfile
import xml.etree.ElementTree as ET


def find_system_uca() -> str | None:
    """Finds the system-default Thunar uca.xml (e.g. /etc/xdg/Thunar/uca.xml)."""
    xdg_dirs = os.environ.get("XDG_CONFIG_DIRS", "/etc/xdg")
    for base in xdg_dirs.split(os.pathsep):
        base = base.strip()
        if not base:
            continue
        candidate = os.path.join(base, "Thunar", "uca.xml")
        if os.path.isfile(candidate):
            return candidate
    return None


def parse_existing(path: str) -> ET.ElementTree:
    tree = ET.parse(path)
    root = tree.getroot()
    if root.tag != "actions":
        raise ValueError(f"Expected <actions> root in {path}, got <{root.tag}>")
    return tree


def load_for_install(path: str) -> ET.ElementTree:
    if os.path.exists(path):
        # Refuse to silently clobber a user's existing uca.xml if it cannot be parsed.
        return parse_existing(path)
    # Thunar does not merge ~/.config/Thunar/uca.xml with /etc/xdg/Thunar/uca.xml;
    # seeding from the system template preserves built-in actions like "Open Terminal Here".
    system_uca = find_system_uca()
    if system_uca is not None:
        try:
            return parse_existing(system_uca)
        except (ET.ParseError, OSError, ValueError):
            pass
    return ET.ElementTree(ET.Element("actions"))


def remove_matching(root: ET.Element, unique_id: str) -> bool:
    removed = False
    for action in list(root.findall("action")):
        uid = action.find("unique-id")
        if uid is not None and (uid.text or "").strip() == unique_id:
            root.remove(action)
            removed = True
    return removed


def add_action(root: ET.Element, unique_id: str, name: str, icon: str, executable: str) -> None:
    remove_matching(root, unique_id)
    action = ET.SubElement(root, "action")
    ET.SubElement(action, "icon").text = icon
    ET.SubElement(action, "name").text = name
    ET.SubElement(action, "submenu").text = ""
    ET.SubElement(action, "unique-id").text = unique_id
    # Thunar expands `%` field codes before passing `<command>` to `/bin/sh -c`,
    # even inside single quotes, so literal `%` in executable paths must be doubled.
    escaped_executable = shlex.quote(executable).replace("%", "%%")
    ET.SubElement(action, "command").text = f"{escaped_executable} --file-manager-share %F"
    ET.SubElement(action, "description").text = ""
    ET.SubElement(action, "range").text = "*"
    ET.SubElement(action, "patterns").text = "*"
    ET.SubElement(action, "startup-notify")
    for tag in (
        "directories",
        "audio-files",
        "image-files",
        "other-files",
        "text-files",
        "video-files",
    ):
        ET.SubElement(action, tag)


def write_xml(tree: ET.ElementTree, path: str) -> None:
    parent = os.path.dirname(path)
    if parent:
        os.makedirs(parent, exist_ok=True)
    if hasattr(ET, "indent"):
        ET.indent(tree, space="  ")
    # A fixed sibling name may already belong to the user or be a symlink.
    handle = tempfile.NamedTemporaryFile(dir=parent or ".", delete=False)
    try:
        with handle:
            tree.write(handle, encoding="utf-8", xml_declaration=True)
            handle.write(b"\n")
        os.replace(handle.name, path)
    except BaseException:
        os.unlink(handle.name)
        raise


def main() -> int:
    if len(sys.argv) < 4:
        return 2
    mode, path, unique_id = sys.argv[1], sys.argv[2], sys.argv[3]
    try:
        if os.path.islink(path):
            raise ValueError(f"Refusing to replace symlink at {path}")
        if mode == "install":
            if len(sys.argv) != 7:
                return 2
            _, _, _, _, name, icon, executable = sys.argv
            tree = load_for_install(path)
            add_action(tree.getroot(), unique_id, name, icon, executable)
            write_xml(tree, path)
            return 0
        if mode == "remove":
            if not os.path.exists(path):
                return 0
            tree = parse_existing(path)
            root = tree.getroot()
            if remove_matching(root, unique_id):
                if len(root.findall("action")) == 0:
                    # Do not leave an empty user uca.xml override that hides /etc/xdg/Thunar/uca.xml.
                    os.remove(path)
                else:
                    write_xml(tree, path)
            return 0
    except (ET.ParseError, OSError, ValueError) as error:
        print(f"windshare thunar-uca: {error}", file=sys.stderr)
        return 1
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
