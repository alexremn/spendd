"""Deterministic synthetic prompts, sized per the traffic table in lab/PLAN.md.

Every sentence carries a canary, so even a truncated capture of prompt text matches the scan: the request's canary
in per-call text, a fixed canary of its own in a cached prefix (which must be byte-identical across calls). The
model is asked to put a marker derived from the request's canary at the start and the end of its reply.
"""

import random

WORDS = (
    "account invoice ledger balance vendor customer payment order shipment region quarter forecast "
    "budget contract renewal discount margin revenue expense audit review policy report summary detail "
    "service support ticket issue request response update status priority team owner schedule delivery "
    "product feature release version change record entry total amount value number period month week "
    "north south east west central early late open closed pending approved rejected draft final "
    "the a of and to in for with on by from at as is was are were be has have will can should may"
).split()

# ponytail: sizes are estimated, not counted (counting tokens is an API call); the preflight run measures them.
TOKENS_PER_WORD = 1.3
CHARS_PER_CANARY_TOKEN = 2  # hyphens and hex split into short tokens


def filler(seed, tokens, canary):
    """About `tokens` tokens of synthetic prose, every sentence opening with `canary`; the same for the same seed."""
    rng = random.Random(seed)
    sentences = []
    left = tokens
    while left > 0:
        n = rng.randint(4, 8)
        sentences.append(f"{canary} " + " ".join(rng.choice(WORDS) for _ in range(n)) + ".")
        left -= n * TOKENS_PER_WORD + len(canary) / CHARS_PER_CANARY_TOKEN
    return " ".join(sentences)


def say(canary, *sentences):
    return " ".join(f"{canary}: {sentence}" for sentence in sentences)


def echo(canary):
    return f"{canary}-ECHO"


def ask(canary, words):
    return say(
        canary,
        f"Reply in about {words} words.",
        f"Begin the reply with the marker {echo(canary)} and end it with the same marker.",
    )


def static_prefix(service, tokens):
    canary = f"SPENDD-CANARY-STATIC-{service}"
    return f"{say(canary, 'Reference material.')}\n\n{filler(f'prefix:{service}', tokens, canary)}"


def summarize(canary, seq):
    body = filler(f"summarize:{seq}", 1350, canary)
    return f"{say(canary, 'Summarize this batch of invoices.')}\n\n{body}\n\n{ask(canary, 100)}"


RAG_PREFIX = static_prefix("support-rag", 2000)


def rag_question(canary, seq):
    question = filler(f"rag:{seq}", 60, canary)
    return f"{say(canary, 'Using the reference material, answer this support question.')} {question}\n\n{ask(canary, 100)}"


def rerank(canary, seq):
    query = filler(f"query:{seq}", 15, canary)
    passages = "\n".join(f"[{i}] {filler(f'rerank:{seq}:{i}', 65, canary)}" for i in range(8))
    head = say(canary, "Rank the passages below by relevance to this query.")
    return f"{head} {query}\n\n{passages}\n\n{ask(canary, 70)}"


RESEARCH_PREFIX = static_prefix("research-agent", 3000)


def research(canary, seq):
    topic = filler(f"research:{seq}", 40, canary)
    steps = say(
        canary,
        "Use the tools lookup_source, compute_metric and check_fact, one tool call per turn, in that order.",
        f'Pass ref="{canary}-ARG" in every tool call.',
        "Then give your answer.",
    )
    return f"{say(canary, 'Research this topic.')} {topic}\n\n{steps}\n\n{ask(canary, 120)}"


def tool_result(canary, tool, seq):
    return f"{filler(f'{tool}:{seq}', 80, canary)} {canary}-RESULT-{tool}."


CLASSIFY_PREFIX = static_prefix("legacy-batch", 1000)  # twice the 512-token cache minimum


def classify(canary, seq, tokens):
    head = say(canary, "Classify this record as billing, shipping or account.")
    return f"{head} {filler(f'classify:{seq}', tokens, canary)}\n\n{ask(canary, 40)}"


def chat(canary, seq):
    message = filler(f"chat:{seq}", 350, canary)
    return f"{say(canary, 'A customer writes the message below.')} {message}\n\n{say(canary, 'Write the reply.')} {ask(canary, 80)}"
