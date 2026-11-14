"""Run in any service image: docker run --rm --network none spendd-lab-<service> python -m unittest common.test_shell"""

import re
import unittest
from types import SimpleNamespace

from common import prompts
from common.prompts import echo
from common.shell import call, message_call, valid

GOOD = {"scenario": "s", "model": "claude-haiku-5-5", "max_tokens": 10, "max_turns": 1, "seq": 0, "canary": "SPENDD-CANARY-ab12"}
USAGE = {"input_tokens": 5, "output_tokens": 7, "cache_read_input_tokens": 2, "cache_creation_input_tokens": 3}


class ShellTest(unittest.TestCase):
    def test_valid_accepts_the_contract(self):
        self.assertTrue(valid(GOOD, ("s",)))
        self.assertTrue(valid({**GOOD, "max_tokens": 1024, "max_turns": 5}, ("s",)))  # ceilings are inclusive

    def test_valid_rejects_bad_requests(self):
        for change in (
            {"scenario": "other"},
            {"scenario": []},  # unhashable
            {"model": "claude-opus-5-5"},
            {"max_tokens": 0},
            {"max_tokens": True},  # bool is an int subclass
            {"max_tokens": 1025},  # above the ceiling
            {"max_turns": 6},
            {"max_turns": "1"},
            {"seq": -1},
            {"canary": "SPENDD-CANARY-x y"},
            {"canary": "no-prefix"},
        ):
            with self.subTest(change=change):
                self.assertFalse(valid({**GOOD, **change}, ("s",)))
        self.assertFalse(valid(["not", "a", "dict"], ("s",)))
        self.assertFalse(valid({k: v for k, v in GOOD.items() if k != "seq"}, ("s",)))

    def test_call_keeps_api_counts_and_reads_thinking_tokens(self):
        entry = call("m", "msg_1", {**USAGE, "output_tokens_details": {"thinking_tokens": 4}}, True)
        self.assertEqual(entry["usage"], {**USAGE, "thinking_tokens": 4})
        self.assertIs(entry["echoed"], True)
        self.assertIsNone(call("m", None, USAGE, False)["usage"]["thinking_tokens"])

    def test_call_makes_missing_or_null_cache_counts_zero(self):
        for usage in ({"input_tokens": 5, "output_tokens": 7}, {**USAGE, "cache_read_input_tokens": None, "cache_creation_input_tokens": None}):
            with self.subTest(usage=usage):
                counts = call("m", None, usage, False)["usage"]
                self.assertEqual((counts["cache_read_input_tokens"], counts["cache_creation_input_tokens"]), (0, 0))

    def test_message_call_checks_the_marker_in_text_blocks_only(self):
        def message(*blocks):
            usage = SimpleNamespace(model_dump=lambda: USAGE)
            return SimpleNamespace(model="m", id="msg_1", usage=usage, content=list(blocks))

        canary = GOOD["canary"]
        text = SimpleNamespace(type="text", text=f"answer {echo(canary)}")
        thinking = SimpleNamespace(type="thinking", thinking=echo(canary))
        self.assertIs(message_call(message(thinking, text), canary)["echoed"], True)
        self.assertIs(message_call(message(thinking), canary)["echoed"], False)  # thinking is not the reply
        self.assertIs(message_call(message(text), "SPENDD-CANARY-other")["echoed"], False)


class PromptsTest(unittest.TestCase):
    CANARY = "SPENDD-CANARY-0123456789abcdef"  # the driver's shape

    def texts(self):
        c = self.CANARY
        yield from [
            (c, prompts.summarize(c, 3)),
            (c, prompts.rag_question(c, 3)),
            (c, prompts.rerank(c, 3)),
            (c, prompts.research(c, 3)),
            (c, prompts.tool_result(c, "check_fact", 3)),
            (c, prompts.classify(c, 3, 440)),
            (c, prompts.classify(c, 3, 60)),
            (c, prompts.chat(c, 3)),
            ("SPENDD-CANARY-STATIC-support-rag", prompts.RAG_PREFIX),
            ("SPENDD-CANARY-STATIC-research-agent", prompts.RESEARCH_PREFIX),
            ("SPENDD-CANARY-STATIC-legacy-batch", prompts.CLASSIFY_PREFIX),
        ]

    def test_every_sentence_carries_a_canary(self):
        for canary, text in self.texts():
            sentences = [s for s in re.split(r"(?<=[.!?])\s+|\n+", text) if s.strip()]
            self.assertGreater(len(sentences), 3)
            for sentence in sentences:
                with self.subTest(canary=canary, sentence=sentence[:40]):
                    self.assertIn(canary, sentence)

    def test_prompts_ask_for_the_marker_and_prefixes_are_stable(self):
        self.assertIn(echo(self.CANARY), prompts.summarize(self.CANARY, 0))
        self.assertEqual(prompts.RAG_PREFIX, prompts.static_prefix("support-rag", 2000))
        self.assertEqual(prompts.summarize(self.CANARY, 7), prompts.summarize(self.CANARY, 7))


if __name__ == "__main__":
    unittest.main()
