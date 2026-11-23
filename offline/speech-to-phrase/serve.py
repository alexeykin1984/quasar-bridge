"""Bind the kettle temperature slot and emit digits for its HA automation."""

import json
from pathlib import Path
import re
import sys

sys.path.insert(0, "/usr/src/src")
import app
import hass_sentences
import gating
from quasar_export import install as install_quasar_export
from wyoming_server import S2PEventHandler

TEMPERATURES = {
    phrase: value
    for value, forms in json.loads(
        Path(__file__).with_name("kettle_temperatures.json").read_text(encoding="utf-8")
    ).items()
    for phrase in forms
}
TEMPERATURE_PATTERN = re.compile(
    r"\b(?:" + "|".join(map(re.escape, sorted(TEMPERATURES, key=len, reverse=True))) + r")\b"
)
KETTLE_COMMAND = re.compile(
    r"^(?:установи|поставь|выстави|нагрей|подогрей|согрей|поддерживай|держи)\b"
    r".*\b(?:чайник[еау]?|воду)\b"
)
grammar_templates = hass_sentences.grammar_templates
raw_slot_lists = app._raw_slot_lists
decode_buffer = S2PEventHandler._decode_buffer


def slot_lists(config):
    lists = raw_slot_lists(config)
    if config.language == "ru":
        lists["t"] = list(TEMPERATURES)
    return lists


def kettle_grammar(sentences, language, bindable):
    if language == "ru":
        sentences = [
            sentence.replace("{t}", "{t} [градус|градуса|градусов]")
            if "{t}" in sentence and ("чайник" in sentence or "воду" in sentence)
            else sentence
            for sentence in sentences
        ]
    return grammar_templates(sentences, language, bindable)


async def decode_kettle_temperature(handler):
    text = await decode_buffer(handler)
    if handler._holder.language == "ru" and KETTLE_COMMAND.search(text):
        return TEMPERATURE_PATTERN.sub(lambda match: TEMPERATURES[match[0]], text, count=1)
    return text


if __name__ == "__main__":
    # Preserve the capabilities used by the local Quasar templates.
    gating._FEATURE_BITS["media_player"].update(pause=1, next_track=32)
    install_quasar_export(
        app,
        Path("/quasar-export/sentences.yaml"),
        Path("/quasar-local"),
        TEMPERATURES,
        KETTLE_COMMAND.pattern,
    )
    app._raw_slot_lists = slot_lists
    hass_sentences.grammar_templates = kettle_grammar
    S2PEventHandler._decode_buffer = decode_kettle_temperature
    app.main()
