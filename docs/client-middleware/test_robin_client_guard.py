import json
import unittest

from robin_client_guard import (
    ADVICE_COMPACT,
    HistoryCompactor,
    SessionController,
    ToolLoopGuard,
)


class TestToolLoopGuard(unittest.TestCase):
    def test_stops_on_three_identical_non_retryable_batches(self):
        guard = ToolLoopGuard(threshold=3)
        for n in range(3):
            calls = [
                {"call_id": f"{n}_{k}", "name": "read_file", "arguments": json.dumps({"path": k})}
                for k in ("a.py", "b.py")
            ]
            results = [
                {"call_id": c["call_id"], "output": {"ok": False, "retryable": False, "error": "missing"}}
                for c in reversed(calls)
            ]
            self.assertEqual(guard.observe(calls, results), n == 2)
        guard.reset()
        self.assertFalse(guard.observe(calls, results))

    def test_allows_polling_and_retryable_errors(self):
        guard = ToolLoopGuard(threshold=3)
        for out in (
            {"ok": True, "status": "pending"},
            {"ok": False, "retryable": True, "error": "timeout"},
            "plain-status-text",
        ):
            for i in range(6):
                calls = [{"call_id": f"c{i}", "name": "poll", "arguments": "{}"}]
                results = [{"call_id": f"c{i}", "output": out}]
                self.assertFalse(guard.observe(calls, results))

    def test_supports_chat_and_custom_shapes(self):
        guard = ToolLoopGuard(threshold=2)
        calls = [{"id": "call_1", "function": {"name": "run", "arguments": '{"cmd":"bad"}'}}]
        results = [{"tool_call_id": "call_1", "content": '{"ok":false,"retryable":false,"error":"denied"}'}]
        self.assertFalse(guard.observe(calls, results))
        calls2 = [{"id": "call_2", "function": {"name": "run", "arguments": '{"cmd":"bad"}'}}]
        results2 = [{"tool_call_id": "call_2", "content": '{"ok":false,"retryable":false,"error":"denied"}'}]
        self.assertTrue(guard.observe(calls2, results2))

    def test_anthropic_blocks_and_custom_error_predicate(self):
        guard = ToolLoopGuard(
            threshold=2,
            error_predicate=lambda out, raw: bool(raw.get("is_error")),
        )
        c1 = [{"id": "toolu_1", "name": "shell", "input": {"cmd": "ls /missing"}}]
        r1 = [{
            "tool_use_id": "toolu_1",
            "is_error": True,
            "content": [{"type": "text", "text": "not found"}],
        }]
        c2 = [{"id": "toolu_2", "name": "shell", "input": {"cmd": "ls /missing"}}]
        r2 = [{
            "tool_use_id": "toolu_2",
            "is_error": True,
            "content": [{"type": "text", "text": "not found"}],
        }]
        self.assertFalse(guard.observe(c1, r1))
        self.assertTrue(guard.observe(c2, r2))


class TestHistoryCompactorAndSessionController(unittest.TestCase):
    def test_compacts_middle_turns_and_preserves_recent_tool_pairs(self):
        items = [
            {"role": "system", "content": "System rules"},
            {"role": "user", "content": "Initial task"},
            {"type": "function_call", "call_id": "c1", "name": "read", "arguments": "{}"},
            {"type": "function_call_output", "call_id": "c1", "output": "A" * 4000},
            {"type": "function_call", "call_id": "c2", "name": "read", "arguments": "{}"},
            {"type": "function_call_output", "call_id": "c2", "output": "B" * 4000},
            {"type": "function_call", "call_id": "c3", "name": "read", "arguments": "{}"},
            {"type": "function_call_output", "call_id": "c3", "output": "recent-1"},
            {"type": "function_call", "call_id": "c4", "name": "verify", "arguments": "{}"},
            {"type": "function_call_output", "call_id": "c4", "output": "recent-2"},
        ]
        ctrl = SessionController(base_cache_key="sess-alpha", compact_threshold_bytes=10_000_000)
        self.assertTrue(ctrl.observe_response_headers({"X-Robin-Context-Advice": ADVICE_COMPACT}))
        out_items, next_key, res = ctrl.prepare_history(items)
        self.assertTrue(res.compacted)
        self.assertEqual(next_key, "sess-alpha:c1")
        self.assertLess(res.after_bytes, res.before_bytes)
        # System + initial user + summary + 2 recent call/output groups (4 items) = 7 items
        self.assertEqual(len(out_items), 7)
        self.assertEqual(out_items[0]["content"], "System rules")
        self.assertEqual(out_items[1]["content"], "Initial task")
        self.assertIn("[Compacted completed turns summary]", out_items[2]["content"])
        # Recent call/output pairs remain intact and paired.
        self.assertEqual(out_items[3]["call_id"], "c3")
        self.assertEqual(out_items[4]["call_id"], "c3")
        self.assertEqual(out_items[5]["call_id"], "c4")
        self.assertEqual(out_items[6]["call_id"], "c4")

    def test_no_op_when_history_short(self):
        compactor = HistoryCompactor(keep_recent_groups=2)
        items = [
            {"role": "user", "content": "hi"},
            {"role": "assistant", "content": "ok"},
        ]
        res = compactor.compact(items)
        self.assertFalse(res.compacted)
        self.assertEqual(res.items, items)

    def test_compacts_anthropic_tool_blocks_and_merges_adjacent_user_turn(self):
        items = [
            {"role": "user", "content": "Initial Anthropic task"},
            {"role": "assistant", "content": [{"type": "tool_use", "id": "tu_1", "name": "read", "input": {"p": "a"}}]},
            {"role": "user", "content": [{"type": "tool_result", "tool_use_id": "tu_1", "content": [{"type": "text", "text": "X" * 2000}]}]},
            {"role": "assistant", "content": [{"type": "tool_use", "id": "tu_2", "name": "read", "input": {"p": "b"}}]},
            {"role": "user", "content": [{"type": "tool_result", "tool_use_id": "tu_2", "content": "recent-b"}]},
            {"role": "assistant", "content": [{"type": "tool_use", "id": "tu_3", "name": "verify", "input": {}}]},
            {"role": "user", "content": [{"type": "tool_result", "tool_use_id": "tu_3", "content": "recent-c"}]},
        ]
        compactor = HistoryCompactor(keep_recent_groups=2)
        res = compactor.compact(items)
        self.assertTrue(res.compacted)
        # Summary must merge into the initial user turn so Anthropic does not get two adjacent user turns.
        self.assertEqual(res.items[0]["role"], "user")
        self.assertIn("Initial Anthropic task", res.items[0]["content"])
        self.assertIn("[Compacted completed turns summary]", res.items[0]["content"])
        self.assertEqual(res.items[1]["role"], "assistant")
        self.assertEqual(res.items[1]["content"][0]["id"], "tu_2")
        self.assertEqual(res.items[2]["content"][0]["tool_use_id"], "tu_2")
        self.assertEqual(res.items[3]["content"][0]["id"], "tu_3")
        self.assertEqual(res.items[4]["content"][0]["tool_use_id"], "tu_3")


if __name__ == "__main__":
    unittest.main()
