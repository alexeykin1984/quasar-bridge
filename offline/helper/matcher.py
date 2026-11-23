"""Nearest known command, like speech-to-phrase: the sentence list is expanded
from speech-to-phrase's hassil templates (built by HA from devices/areas)."""

import itertools
import logging
import os
import re
import time
from difflib import SequenceMatcher

import yaml
from hassil import Intents
from hassil.sample import sample_intents
from rapidfuzz import fuzz, process

log = logging.getLogger("quasar-offline.matcher")
MAX_SENTENCES = 800_000


def norm(text: str) -> str:
    text = text.lower().replace("ё", "е")
    text = re.sub(r"[^\w\s]", " ", text)
    return re.sub(r"\s+", " ", text).strip()


TAIL_CUTOFF = float(os.environ.get("MATCH_TAIL_CUTOFF", "65"))


def tails(a: str, b: str) -> tuple[str, str]:
    """The parts of two sentences after their common leading words."""
    wa, wb = a.split(), b.split()
    i = 0
    while i < min(len(wa), len(wb)) and wa[i] == wb[i]:
        i += 1
    return " ".join(wa[i:]), " ".join(wb[i:])


# words that may be dropped from what was heard (fillers, wake-word remnants)
FILLERS = {"алиса", "пожалуйста", "ну", "а", "и", "это", "давай", "ка", "плиз"}


def aligned(q: str, cand: str) -> bool:
    """Word-level sanity check: a fix may change word endings or mishear a
    word starting with the same letter («родительском»→«родители»), add a
    short preposition, or drop a filler — but not swap one word for another
    («белый»/«зеленый»→«левый») or drop a real word («выключи 1 свет»)."""
    wq, wc = q.split(), cand.split()
    for op, i1, i2, j1, j2 in SequenceMatcher(None, wq, wc, autojunk=False).get_opcodes():
        if op == "equal":
            continue
        if op in ("delete", "replace") and i2 - i1 > j2 - j1:
            # more words heard than kept: the extra ones must be fillers
            extra = wq[i1 + (j2 - j1):i2] if op == "replace" else wq[i1:i2]
            if any(w not in FILLERS for w in extra):
                return False
        if op in ("insert", "replace") and j2 - j1 > i2 - i1:
            extra = wc[j1 + (i2 - i1):j2] if op == "replace" else wc[j1:j2]
            if any(len(w) > 2 for w in extra):
                return False
        if op == "replace":
            for a, b in zip(wq[i1:i2], wc[j1:j2]):
                if a[0] != b[0]:
                    return False
    return True


def drop_wildcards(data: dict) -> dict:
    """HA hands speech-to-phrase the sentences of automation conversation
    triggers too; their {slots} are free-text wildcards with no list, which
    hassil cannot expand. Such sentences are left out (the automation has a
    list-based copy in speechtophrase_custom when it should be matched)."""
    defined = set((data.get("lists") or {}).keys())
    for intent in (data.get("intents") or {}).values():
        for group in intent.get("data") or []:
            group["sentences"] = [s for s in group.get("sentences") or []
                                  if set(re.findall(r"\{(\w+)(?::\w+)?\}", s)) <= defined]
    return data


class Matcher:
    def __init__(self, path: str, cutoff: float):
        self.path, self.cutoff = path, cutoff
        self.mtime = 0.0
        self.sentences: list[str] = []
        self.known: set[str] = set()
        self.kettle_temperatures: dict[str, str] = {}
        self.temperature_pattern: re.Pattern | None = None
        self.kettle_command_pattern: re.Pattern | None = None

    def _load(self) -> None:
        try:
            mtime = os.path.getmtime(self.path)
        except OSError:
            return
        if mtime == self.mtime:
            return
        started = time.monotonic()
        with open(self.path, encoding="utf-8") as f:
            data = yaml.safe_load(f)
        temperatures = data.get("kettle_temperatures", {})
        kettle_pattern = data.get("kettle_command_pattern")
        intents = Intents.from_dict(drop_wildcards(data))
        known = {norm(text) for _, text in itertools.islice(
            sample_intents(intents, language="ru", expand_ranges=False), MAX_SENTENCES)}
        known.discard("")
        temperature_pattern = None
        if temperatures:
            forms = sorted(temperatures, key=len, reverse=True)
            temperature_pattern = re.compile(r"\b(?:" + "|".join(map(re.escape, forms)) + r")\b")
        self.kettle_temperatures = temperatures
        self.temperature_pattern = temperature_pattern
        self.kettle_command_pattern = re.compile(kettle_pattern) if kettle_pattern else None
        self.sentences, self.known, self.mtime = sorted(known), known, mtime
        log.info("loaded %d command sentences in %.1fs", len(known), time.monotonic() - started)

    def match(self, text: str) -> tuple[str, float]:
        """(nearest sentence or "", score). Same first word (the action) is
        required: «включи»/«выключи» differ by one letter but mean the opposite."""
        self._load()
        q = norm(text)
        if self.temperature_pattern and self.kettle_command_pattern and self.kettle_command_pattern.search(q):
            q = self.temperature_pattern.sub(
                lambda match: self.kettle_temperatures[match[0]], q, count=1
            )
        if not q or not self.sentences:
            return "", 0.0
        if q in self.known:
            return q, 100.0
        if q.startswith("то ") and q[3:] in self.known:
            return q[3:], 100.0
        first, separator, repeated = q.partition(" алиса ")
        if separator and first == repeated and first in self.known:
            return first, 100.0
        verb = q.split()[0]
        best, best_score = "", 0.0
        for cand, score, _ in process.extract(q, self.sentences, scorer=fuzz.ratio, limit=8, score_cutoff=self.cutoff):
            if cand.split()[0] != verb:
                continue
            # the differing tail (usually the room/device) must itself be close:
            # «…свет враге» must not become «…свет в туалет»
            if fuzz.ratio(*tails(q, cand)) < TAIL_CUTOFF:
                continue
            # do not invent «весь/все» the speaker did not say
            if re.search(r"\b(весь|все)\b", cand) and not re.search(r"\b(весь|все)\b", q):
                continue
            if not aligned(q, cand):
                continue
            if score > best_score:
                best, best_score = cand, score
        return best, best_score
