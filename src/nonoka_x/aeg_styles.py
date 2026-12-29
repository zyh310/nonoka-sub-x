"""Keep the shared Aeg style definitions and their ASS node slots in sync."""

from __future__ import annotations

import re
from collections import Counter
from typing import Any, Iterator

from .axis import _ASS_STYLE_FALLBACK

_STYLE_SECTIONS = {"v4+ styles", "v4.00+ styles", "v4 styles"}
_EXTENSION = re.compile(r";\s*nonokastyleext\s*:\s*([^,]+),", re.IGNORECASE)
# Match the shared sheet's defaults when a retained style introduces a column.
_FIELD_DEFAULTS = {**_ASS_STYLE_FALLBACK, "marginl": "12", "marginr": "12"}


class AegStyleMergeError(ValueError):
    pass


def _section_name(line: str) -> str | None:
    line = line.strip()
    if line.startswith("[") and line.endswith("]"):
        return line[1:-1].strip().casefold()
    return None


def _style_lines(lines: list[str]) -> Iterator[tuple[int, str | None]]:
    section = None
    for index, raw in enumerate(lines):
        heading = _section_name(raw)
        if heading is not None:
            section = heading
            if section not in _STYLE_SECTIONS:
                yield index, None
        elif section in _STYLE_SECTIONS:
            yield index, raw


def _style_rows(lines: list[str]) -> tuple[list[int], dict[int, dict[str, str]]]:
    formats: list[int] = []
    rows: dict[int, dict[str, str]] = {}
    columns: list[str] = []
    for index, raw in _style_lines(lines):
        if raw is None:
            columns = []
            continue
        key, separator, body = raw.partition(":")
        if not separator:
            continue
        field = key.strip().casefold()
        if field == "format":
            columns = [name.strip().casefold() for name in body.split(",") if name.strip()]
            formats.append(index)
        elif field == "style" and "name" in columns:
            values = body.split(",", len(columns) - 1)
            values.extend([""] * (len(columns) - len(values)))
            rows[index] = {name: value.strip() for name, value in zip(columns, values)}
    return formats, rows


def shared_style_names(styles: Any) -> list[str]:
    if not isinstance(styles, str):
        return []
    _, rows = _style_rows(styles.splitlines())
    return [row["name"] for row in rows.values()]


def retain_user_styles(result: str, previous: str, nodes: list[dict[str, Any]]) -> str:
    """Append unoccupied names to the result sheet and its ASS node slots."""
    result_lines = result.splitlines()
    previous_lines = previous.splitlines()
    formats, result_rows = _style_rows(result_lines)
    _, previous_rows = _style_rows(previous_lines)
    result_names = {row["name"] for row in result_rows.values()}
    retained = [row for row in previous_rows.values() if row["name"] not in result_names]
    if not retained:
        return result

    rows = [*result_rows.values(), *retained]
    columns = list(dict.fromkeys(column for row in rows for column in row))
    # Only the last field can contain the rest of a comma-delimited record.
    rest_columns = {column for row in rows for column, value in row.items() if "," in value}
    if len(rest_columns) > 1:
        raise AegStyleMergeError("样式表中有多个含逗号的末列字段，无法合并为同一个 Format")
    if rest_columns:
        last_column = rest_columns.pop()
        columns.remove(last_column)
        columns.append(last_column)

    def style_line(row: dict[str, str]) -> str:
        return "Style: " + ",".join(row.get(column, _FIELD_DEFAULTS.get(column, "")) for column in columns)

    format_line = "Format: " + ", ".join(columns)
    for index in formats:
        result_lines[index] = format_line
    for index, row in result_rows.items():
        result_lines[index] = style_line(row)

    counts = Counter(row["name"] for row in retained)
    occurrences: Counter[str] = Counter()
    appended_nodes: list[dict[str, Any]] = []
    appended_styles: list[str] = []
    for row in retained:
        name = row["name"]
        node: dict[str, Any] = {"kind": "style", "name": name}
        if counts[name] > 1:
            node["occurrence"] = occurrences[name]
            occurrences[name] += 1
        appended_nodes.append(node)
        appended_styles.append(style_line(row))
    for _, raw in _style_lines(previous_lines):
        if raw is None:
            continue
        match = _EXTENSION.match(raw.strip())
        if match and match[1].strip() in counts:
            appended_nodes.append({"kind": "raw", "text": raw, "ending": "\n"})
            appended_styles.append(raw)

    if formats:
        insert_at = max(max(formats), max(result_rows, default=-1)) + 1
    else:
        insert_at = next((i for i, line in enumerate(result_lines) if _section_name(line) == "events"), len(result_lines))
        appended_styles[:0] = ["[V4+ Styles]", format_line]
    result_lines[insert_at:insert_at] = appended_styles
    _insert_style_nodes(nodes, format_line, appended_nodes)
    return "\n".join(result_lines) + ("\n" if result.endswith("\n") else "")


def _insert_style_nodes(
    nodes: list[dict[str, Any]], format_line: str, appended: list[dict[str, Any]]
) -> None:
    style_heading = None
    style_end = 0
    first_events = len(nodes)
    section = None
    has_format = False
    for index, node in enumerate(nodes):
        if node["kind"] == "raw":
            raw = node["text"]
            heading = _section_name(raw)
            if heading is not None:
                section = heading
                if section == "events":
                    first_events = min(first_events, index)
                if section in _STYLE_SECTIONS:
                    style_heading = index
                    style_end = index + 1
                    has_format = False
                continue
            key, separator, _ = raw.partition(":")
            if section in _STYLE_SECTIONS and separator and key.strip().casefold() == "format":
                node["text"] = format_line
                has_format = True
        if section in _STYLE_SECTIONS:
            style_end = index + 1

    if style_heading is None:
        appended[:0] = [
            {"kind": "raw", "text": "[V4+ Styles]", "ending": "\n"},
            {"kind": "raw", "text": format_line, "ending": "\n"},
        ]
        style_end = first_events
    elif not has_format:
        nodes.insert(style_heading + 1, {"kind": "raw", "text": format_line, "ending": "\n"})
        style_end += 1
    if style_end and nodes[style_end - 1]["kind"] == "raw" and not nodes[style_end - 1]["ending"]:
        nodes[style_end - 1]["ending"] = "\n"
    nodes[style_end:style_end] = appended
