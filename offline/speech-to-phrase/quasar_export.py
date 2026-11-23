"""Publish the successful 2.2 grammar inputs in Quasar's Hassil format."""

from contextvars import ContextVar
import json
import logging
import os
from pathlib import Path
import re
from tempfile import NamedTemporaryFile
from threading import Lock

import yaml

_LOGGER = logging.getLogger(__name__)
_INPUTS = ContextVar("quasar_export_inputs", default=None)
_RANGE = re.compile(r"\{([\d.,/ -]+)(?::\w+)?\}")
_RANGE_ITEM = re.compile(r"(-?\d+)(?:\s*\.\.\s*(-?\d+)(?:/\s*(-?\d+))?)?")
_SLOT = re.compile(r"\{(\w+)(?::\w+)?\}")
_NUMERIC_LISTS = {
    "brightness": range(5, 101, 5),
    "position": range(10, 101, 10),
    "seconds": range(10, 61, 5),
    "hours": range(2, 25),
}
_FEATURES = {
    "light_supports_brightness": "brightness",
    "light_supports_color": "color",
    "cover_supports_position": "set_position",
    "media_player_supports_pause": "pause",
    "media_player_supports_next_track": "next_track",
    "media_player_supports_volume_set": "volume_set",
}


def _local_groups(directory, entities, slots):
    groups, lists, rules = [], {}, {}
    for source in sorted(directory.glob("*.yaml")):
        data = yaml.safe_load(source.read_text(encoding="utf-8"))
        lists.update(data.get("lists", {}))
        rules.update(data.get("expansion_rules", {}))
        for intent in data.get("intents", {}).values():
            groups.extend(intent["data"])

    for name, values in _NUMERIC_LISTS.items():
        lists.setdefault(name, {"values": [str(value) for value in values]})
    for name in ("area", "floor"):
        lists[name] = {"values": sorted(set(slots.get(name, [])))}

    names = {}
    for group in groups:
        sentences = group["sentences"]
        if not any("{name}" in sentence for sentence in sentences):
            continue
        required = group.get("requires_context", {})
        domains = required.get("domain", [])
        features = {feature for key, feature in _FEATURES.items() if required.get(key)}
        scope = (tuple(domains), tuple(sorted(features)))
        if scope not in names:
            key = f"local_names_{len(names)}"
            names[scope] = key
            lists[key] = {
                "values": sorted({
                    record["name"]
                    for record in entities
                    if (not domains or record["domain"] in domains)
                    and features <= set(record.get("features") or [])
                })
            }
        group["sentences"] = [
            sentence.replace("{name}", "{" + names[scope] + "}")
            for sentence in sentences
        ]
    return groups, lists, rules


def _payload(templates, values, entities, slots, local_dir, temperatures, kettle_pattern):
    groups, lists, rules = _local_groups(local_dir, entities, slots)
    available = {key: f"ctc_{key}" for key in values}
    for key, entries in values.items():
        if key == "t":
            entries = sorted(set(entries) | set(temperatures.values()))
        lists[available[key]] = {"values": entries}

    def range_list(match):
        spec = match[1].strip()
        single = re.fullmatch(r"(-?\d+\.\.-?\d+),(-?\d+)", spec)
        items = [f"{single[1]}/{single[2]}"] if single else spec.split(",")
        numbers = []
        for item in items:
            parsed = _RANGE_ITEM.fullmatch(item.strip())
            if parsed is None:
                raise ValueError(f"Unsupported numeric range {spec!r}")
            first, last, step = (int(value) if value else None for value in parsed.groups())
            if last is None:
                numbers.append(str(first))
            else:
                step = step or 1
                numbers.extend(str(n) for n in range(first, last + (1 if step > 0 else -1), step))
        key = "ctc_range_" + re.sub(r"[^0-9]+", "_", spec.replace("-", "n_"))
        lists.setdefault(key, {"values": numbers})
        return "{" + key + "}"

    ctc_sentences = []
    for sentence in templates:
        if any(name not in available for name in _SLOT.findall(sentence)):
            continue
        sentence = _SLOT.sub(lambda match: "{" + available[match[1]] + "}", sentence)
        ctc_sentences.append(_RANGE.sub(range_list, sentence))
    groups.insert(0, {"sentences": ctc_sentences})
    nonempty = {name for name, slot in lists.items() if slot.get("values")}
    for group in groups:
        group["sentences"] = [
            sentence for sentence in group["sentences"]
            if nonempty.issuperset(_SLOT.findall(sentence))
        ]
    groups = [group for group in groups if group["sentences"]]
    return {
        "language": "ru",
        "intents": {"QuasarCommand": {"data": groups}},
        "lists": lists,
        "expansion_rules": rules,
        "kettle_temperatures": temperatures,
        "kettle_command_pattern": kettle_pattern,
    }


def install(app, output, local_dir, temperatures, kettle_pattern):
    assemble = app.training.assemble
    ensure_trained = app._ensure_trained
    last_export = None
    publish_lock = Lock()

    def capture(*args, **kwargs):
        result = assemble(*args, **kwargs)
        if (capture_into := _INPUTS.get()) is not None:
            capture_into.append(result)
        return result

    def train_and_publish(cfg, lang, meta, entities, slot_lists, data_dir, *args, **kwargs):
        nonlocal last_export
        inputs = []
        context_token = _INPUTS.set(inputs)
        try:
            changed = ensure_trained(
                cfg, lang, meta, entities, slot_lists, data_dir, *args, **kwargs
            )
        finally:
            _INPUTS.reset(context_token)
        if lang != "ru" or not inputs or not inputs[-1][0]:
            return changed
        templates, values = inputs[-1]
        grammar = data_dir / lang / "grammar.fst"
        if not grammar.exists():
            return changed
        fingerprint = app._fingerprint(templates, values, cfg.backend, app._model_id(cfg, lang))
        metadata = json.loads(grammar.with_name("grammar.meta.json").read_text())
        if metadata["fingerprint"] != fingerprint:
            return changed
        try:
            data = _payload(templates, values, entities, slot_lists, local_dir, temperatures, kettle_pattern)
            contents = yaml.safe_dump(data, allow_unicode=True, sort_keys=False)
            if contents != last_export or not output.is_file():
                output.parent.mkdir(parents=True, exist_ok=True)
                with NamedTemporaryFile(mode="w", encoding="utf-8", dir=output.parent,
                                        delete=False) as stream:
                    temporary_path = Path(stream.name)
                    stream.write(contents)
                try:
                    temporary_path.chmod(0o644)
                    os.replace(temporary_path, output)
                finally:
                    temporary_path.unlink(missing_ok=True)
                last_export = contents
                _LOGGER.info("Published Quasar grammar to %s", output)
        except Exception:
            _LOGGER.exception("Quasar grammar export failed; will retry")
        return changed

    def locked_train_and_publish(*args, **kwargs):
        with publish_lock:
            return train_and_publish(*args, **kwargs)

    app.training.assemble = capture
    app._ensure_trained = locked_train_and_publish
