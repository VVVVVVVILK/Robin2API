"""Reusable client-side middleware for ROBIN2API long tool chains.

Provides:
- ToolLoopGuard: stops consecutive identical non-retryable tool failures without
  interfering with normal polling or retryable errors.
- HistoryCompactor: reacts to `X-Robin-Context-Advice: compact-completed-turns`
  (or a local byte budget) by replacing completed historical turns with a
  deterministic summary while preserving system/initial instructions and any
  active tool call/output pairs.
- SessionController: orchestrates request preparation, header observation, and
  cache-key rotation after compaction.
"""

from __future__ import annotations

import hashlib
import json
from dataclasses import dataclass
from typing import Any, Callable, Mapping, Sequence

ADVICE_HEADER = "x-robin-context-advice"
ADVICE_COMPACT = "compact-completed-turns"
DEFAULT_COMPACT_THRESHOLD_BYTES = 3_500_000


def _canonical_digest(obj: Any) -> bytes:
    raw = json.dumps(obj, sort_keys=True, allow_nan=False, separators=(",", ":"))
    return hashlib.sha256(raw.encode("utf-8")).digest()


def _normalize_arguments(raw: Any) -> Any:
    if isinstance(raw, str):
        text = raw.strip()
        if not text:
            return {}
        try:
            return json.loads(text)
        except json.JSONDecodeError:
            return raw
    return raw


def _extract_call_fields(call: Mapping[str, Any]) -> tuple[str, str | None, str, Any] | None:
    call_id = call.get("call_id") or call.get("id")
    if not isinstance(call_id, str) or not call_id:
        return None
    fn = call.get("function")
    if isinstance(fn, Mapping):
        name = fn.get("name")
        args = _normalize_arguments(fn.get("arguments", "{}"))
    else:
        name = call.get("name")
        if "arguments" in call:
            args = _normalize_arguments(call.get("arguments"))
        elif "input" in call:
            args = _normalize_arguments(call.get("input"))
        else:
            args = {}
    if not isinstance(name, str) or not name:
        return None
    namespace = call.get("namespace")
    if namespace is not None and not isinstance(namespace, str):
        namespace = str(namespace)
    return call_id, namespace, name, args


def _extract_result_fields(result: Mapping[str, Any]) -> tuple[str, Any] | None:
    call_id = result.get("call_id") or result.get("tool_call_id") or result.get("tool_use_id")
    if not isinstance(call_id, str) or not call_id:
        return None
    if "output" in result:
        out = result["output"]
    elif "content" in result:
        out = result["content"]
    else:
        return None
    if isinstance(out, list):
        texts: list[str] = []
        for blk in out:
            if isinstance(blk, Mapping) and blk.get("type") == "text" and isinstance(blk.get("text"), str):
                texts.append(blk["text"])
        if texts:
            out = "\n".join(texts)
    if isinstance(out, str):
        stripped = out.strip()
        if stripped.startswith("{") and stripped.endswith("}"):
            try:
                out = json.loads(stripped)
            except json.JSONDecodeError:
                pass
    return call_id, out


def _default_is_non_retryable_error(out: Any, raw_result: Mapping[str, Any]) -> bool:
    if isinstance(out, dict):
        return (
            out.get("ok") is False
            and out.get("retryable") is False
            and bool(out.get("error"))
        )
    return False


class ToolLoopGuard:
    """Detects repeated identical non-retryable tool failures across consecutive turns."""

    def __init__(
        self,
        threshold: int = 3,
        error_predicate: Callable[[Any, Mapping[str, Any]], bool] | None = None,
    ) -> None:
        if threshold < 2:
            raise ValueError("threshold must be >= 2")
        self.threshold = threshold
        self._error_predicate = error_predicate or _default_is_non_retryable_error
        self.reset()

    def reset(self) -> None:
        self._last_signature: tuple[bytes, ...] | None = None
        self._consecutive = 0

    @property
    def consecutive_failures(self) -> int:
        return self._consecutive

    def observe(
        self,
        calls: Sequence[Mapping[str, Any]],
        results: Sequence[Mapping[str, Any]],
    ) -> bool:
        """Returns True when identical non-retryable failures reach threshold."""
        prev_sig, prev_count = self._last_signature, self._consecutive
        self.reset()
        if not calls or len(calls) != len(results):
            return False
        by_id: dict[str, Any] = {}
        raw_by_id: dict[str, Mapping[str, Any]] = {}
        for raw_res in results:
            parsed = _extract_result_fields(raw_res)
            if parsed is None or parsed[0] in by_id:
                return False
            by_id[parsed[0]] = parsed[1]
            raw_by_id[parsed[0]] = raw_res
        records: list[bytes] = []
        for raw_call in calls:
            parsed_call = _extract_call_fields(raw_call)
            if parsed_call is None:
                return False
            call_id, namespace, name, args = parsed_call
            if call_id not in by_id:
                return False
            out = by_id.pop(call_id)
            raw_res = raw_by_id.pop(call_id)
            if not self._error_predicate(out, raw_res):
                return False
            records.append(_canonical_digest([namespace, name, args, out]))
        if by_id:
            return False
        signature = tuple(sorted(records))
        self._last_signature = signature
        self._consecutive = prev_count + 1 if signature == prev_sig else 1
        return self._consecutive >= self.threshold


def _has_block_type(item: Mapping[str, Any], block_type: str) -> bool:
    content = item.get("content")
    if not isinstance(content, list):
        return False
    return any(isinstance(b, Mapping) and b.get("type") == block_type for b in content)


def _item_is_tool_call(item: Mapping[str, Any]) -> bool:
    typ = item.get("type")
    if typ in ("function_call", "custom_tool_call"):
        return True
    if item.get("role") == "assistant" and item.get("tool_calls"):
        return True
    if item.get("role") == "assistant" and _has_block_type(item, "tool_use"):
        return True
    return False


def _item_is_tool_output(item: Mapping[str, Any]) -> bool:
    typ = item.get("type")
    if typ in ("function_call_output", "custom_tool_call_output"):
        return True
    if item.get("role") == "tool":
        return True
    if item.get("role") == "user" and _has_block_type(item, "tool_result"):
        return True
    return False


def _item_summary_line(item: Mapping[str, Any], max_chars: int = 160) -> str:
    typ = item.get("type")
    role = item.get("role")
    if typ in ("function_call", "custom_tool_call"):
        name = item.get("name", "unknown")
        cid = item.get("call_id", "")
        return f"call {name} ({cid})"
    if typ in ("function_call_output", "custom_tool_call_output"):
        cid = item.get("call_id", "")
        text = str(item.get("output", "")).replace("\n", " ").strip()
        if len(text) > max_chars:
            text = text[:max_chars] + "..."
        return f"result ({cid}): {text}"
    content = item.get("content", "")
    if not isinstance(content, str):
        content = json.dumps(content, ensure_ascii=False, separators=(",", ":"))
    text = content.replace("\n", " ").strip()
    if len(text) > max_chars:
        text = text[:max_chars] + "..."
    label = str(role or typ or "item")
    return f"{label}: {text}"


def _group_turns(items: Sequence[Mapping[str, Any]]) -> list[list[Mapping[str, Any]]]:
    """Groups flat Responses/Chat items into atomic units so tool calls stay paired with outputs."""
    groups: list[list[Mapping[str, Any]]] = []
    i = 0
    n = len(items)
    while i < n:
        cur = items[i]
        if _item_is_tool_call(cur):
            grp = [cur]
            i += 1
            while i < n and _item_is_tool_call(items[i]):
                grp.append(items[i])
                i += 1
            while i < n and _item_is_tool_output(items[i]):
                grp.append(items[i])
                i += 1
            groups.append(grp)
            continue
        groups.append([cur])
        i += 1
    return groups


@dataclass
class CompactionResult:
    items: list[dict[str, Any]]
    compacted: bool
    before_bytes: int
    after_bytes: int
    dropped_groups: int


class HistoryCompactor:
    """Compacts completed middle turns deterministically without breaking tool history."""

    def __init__(
        self,
        keep_recent_groups: int = 2,
        summary_max_lines: int = 24,
    ) -> None:
        if keep_recent_groups < 1:
            raise ValueError("keep_recent_groups must be >= 1")
        self.keep_recent_groups = keep_recent_groups
        self.summary_max_lines = summary_max_lines

    def compact(self, items: Sequence[Mapping[str, Any]]) -> CompactionResult:
        raw_list = [dict(x) for x in items]
        before_bytes = len(json.dumps(raw_list, ensure_ascii=False).encode("utf-8"))
        groups = _group_turns(raw_list)
        if len(groups) <= self.keep_recent_groups + 1:
            return CompactionResult(raw_list, False, before_bytes, before_bytes, 0)

        # Preserve leading system/developer instructions plus the first user task group.
        head_end = 0
        while head_end < len(groups) and groups[head_end][0].get("role") in ("system", "developer"):
            head_end += 1
        if head_end < len(groups):
            head_end += 1

        tail_start = max(head_end, len(groups) - self.keep_recent_groups)
        middle = groups[head_end:tail_start]
        if not middle:
            return CompactionResult(raw_list, False, before_bytes, before_bytes, 0)

        lines: list[str] = []
        for grp in middle:
            for item in grp:
                lines.append("- " + _item_summary_line(item))
        if len(lines) > self.summary_max_lines:
            omitted = len(lines) - self.summary_max_lines
            lines = lines[: self.summary_max_lines] + [f"- ... ({omitted} more compacted items)"]

        summary_msg = {
            "role": "user",
            "content": "[Compacted completed turns summary]\n" + "\n".join(lines),
        }
        is_anthropic = any(
            _has_block_type(it, "tool_use") or _has_block_type(it, "tool_result")
            for it in raw_list
        )
        compacted_items: list[dict[str, Any]] = []
        for grp in groups[:head_end]:
            compacted_items.extend(dict(x) for x in grp)
        if is_anthropic and compacted_items and compacted_items[-1].get("role") == "user":
            prev_content = compacted_items[-1].get("content")
            summary_text = summary_msg["content"]
            if isinstance(prev_content, str):
                compacted_items[-1]["content"] = prev_content + "\n\n" + summary_text
            elif isinstance(prev_content, list):
                compacted_items[-1]["content"] = list(prev_content) + [
                    {"type": "text", "text": summary_text}
                ]
            else:
                compacted_items.append(summary_msg)
        else:
            compacted_items.append(summary_msg)
        for grp in groups[tail_start:]:
            compacted_items.extend(dict(x) for x in grp)

        after_bytes = len(json.dumps(compacted_items, ensure_ascii=False).encode("utf-8"))
        return CompactionResult(
            items=compacted_items,
            compacted=True,
            before_bytes=before_bytes,
            after_bytes=after_bytes,
            dropped_groups=len(middle),
        )


class SessionController:
    """Coordinates ROBIN2API advice headers, history compaction, cache-key rotation, and loop guard."""

    def __init__(
        self,
        base_cache_key: str,
        compact_threshold_bytes: int = DEFAULT_COMPACT_THRESHOLD_BYTES,
        loop_threshold: int = 3,
        keep_recent_groups: int = 2,
    ) -> None:
        self.base_cache_key = base_cache_key
        self.compact_threshold_bytes = compact_threshold_bytes
        self.epoch = 0
        self.compaction_requested = False
        self.guard = ToolLoopGuard(threshold=loop_threshold)
        self.compactor = HistoryCompactor(keep_recent_groups=keep_recent_groups)

    @property
    def prompt_cache_key(self) -> str:
        if self.epoch == 0:
            return self.base_cache_key
        return f"{self.base_cache_key}:c{self.epoch}"

    def on_new_user_turn(self) -> None:
        self.guard.reset()

    def observe_response_headers(self, headers: Mapping[str, str]) -> bool:
        for k, v in headers.items():
            if k.lower() == ADVICE_HEADER and ADVICE_COMPACT in v.lower():
                self.compaction_requested = True
                return True
        return False

    def observe_tool_batch(
        self,
        calls: Sequence[Mapping[str, Any]],
        results: Sequence[Mapping[str, Any]],
    ) -> bool:
        return self.guard.observe(calls, results)

    def prepare_history(self, items: Sequence[Mapping[str, Any]]) -> tuple[list[dict[str, Any]], str, CompactionResult]:
        raw_list = [dict(x) for x in items]
        size = len(json.dumps(raw_list, ensure_ascii=False).encode("utf-8"))
        if self.compaction_requested or size >= self.compact_threshold_bytes:
            res = self.compactor.compact(raw_list)
            self.compaction_requested = False
            if res.compacted:
                self.epoch += 1
                return res.items, self.prompt_cache_key, res
            return raw_list, self.prompt_cache_key, res
        return raw_list, self.prompt_cache_key, CompactionResult(raw_list, False, size, size, 0)
