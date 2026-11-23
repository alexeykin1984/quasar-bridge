"""quasar-offline: STT/TTS helper for quasar-bridge when Yandex is unreachable.

POST /stt  body = Ogg Opus from the speaker  -> {"text": "...", "engine": "...", "endpoint": true}
           ?final=0: only recognise when the phrase has ended (trailing silence),
           otherwise {"endpoint": false} — the bridge polls while listening
POST /tts  {"text": "..."}                   -> audio/ogg (Opus) for the speaker
GET  /healthz

Recognition and synthesis go through Home Assistant (local engines), audio
conversion through ffmpeg. Auth: "Authorization: Bearer <SECRET>".
"""

import array
import asyncio
import difflib
import json
import math
import logging
import os
import re
import time

from aiohttp import ClientSession, ClientTimeout, web

from matcher import Matcher
from wyoming.asr import Transcribe, Transcript
from wyoming.audio import AudioChunk, AudioStart, AudioStop
from wyoming.client import AsyncTcpClient

HA_URL = os.environ.get("HA_URL", "http://127.0.0.1:8123").rstrip("/")
HA_TOKEN = os.environ["HA_TOKEN"]
SECRET = os.environ.get("SECRET", "")
# whisper first: speech-to-phrase always picks the nearest known phrase and
# turned a quiet «выключи свет» into «включи пылесос»
STT_ENGINES = [e for e in os.environ.get("STT_ENGINES", "stt.faster_whisper,stt.speech_to_phrase").split(",") if e]
STT_LANGUAGE = os.environ.get("STT_LANGUAGE", "ru")
TTS_ENGINE = os.environ.get("TTS_ENGINE", "tts.silero_server")
TTS_LANGUAGE = os.environ.get("TTS_LANGUAGE", "ru")
TTS_VOICE = os.environ.get("TTS_VOICE", "")
PORT = int(os.environ.get("PORT", "8790"))
DEBUG_DIR = os.environ.get("DEBUG_DIR", "")  # save received audio for analysis
MATCHER = Matcher(os.environ.get("SENTENCES", "/sentences.yaml"), float(os.environ.get("MATCH_CUTOFF", "85")))

log = logging.getLogger("quasar-offline")
MARKUP = re.compile(r"</?speaker[^<>]*>|\bsil\s*<\[\s*\d+\s*\]>|\+(?=[АЕЁИОУЫЭЮЯаеёиоуыэюя])")
# wake word as whisper hears it after the boost: Алиса / Ариса / Олиса / Алис…
# (+ a leading «это» — whisper's reading of the «…са» tail)
# (+ just the «…са»/«…иса» tail when the wake word was cut at SpotterEnd)
WAKE = re.compile(r"^\s*(?:(?:[ао]?[лр]и[сз]\w*|яндекс\w*|и?са)[\s,.!?-]+)?(?:это[\s,.!?-]+)?", re.I)
# typical whisper output on unintelligible audio — treat as nothing heard
HALLUCINATION = re.compile(r"продолжение следует|добро пожаловать|спасибо за (просмотр|внимание)|субтитр|подписывайтесь|редактор субтитров|до новых встреч", re.I)
# whisper hears «выключи» as «выключил / выключен / выключить»; Assist wants the imperative
VERBS = [
    (re.compile(r"^(вы|от)?ключ(?:ил[аи]?|ен[аоы]?|ить|ите|ит|ает|аю|им)\b", re.I), lambda m: ("вы" if m.group(1) else "") + "ключи"),
    (re.compile(r"^откр(?:ыл[аи]?|ыть|ыт[аоы]?|ойте)\b", re.I), lambda m: "открой"),
    (re.compile(r"^закр(?:ыл[аи]?|ыть|ыт[аоы]?|ойте)\b", re.I), lambda m: "закрой"),
    (re.compile(r"^запуст(?:ил[аи]?|ить|ите)\b", re.I), lambda m: "запусти"),
    (re.compile(r"^останов(?:ил[аи]?|ить|ите)\b", re.I), lambda m: "останови"),
]


def normalize(text: str) -> str:
    text = re.sub(r"[.,!?…]", " ", text).strip().lower()
    text = re.sub(r"\s+", " ", text)
    for rx, repl in VERBS:
        text = rx.sub(repl, text, count=1)
    return text


STOP = {"включи", "выключи", "открой", "закрой", "запусти", "останови", "в", "на", "во", "и", "весь", "все", "всё"}


def shared_word(a: str, b: str) -> bool:
    """A content word (not a verb/preposition) present in both, by its first 4 letters."""
    wa = {w[:4] for w in normalize(a).split() if w not in STOP and len(w) >= 3}
    wb = {w[:4] for w in normalize(b).split() if w not in STOP and len(w) >= 3}
    return bool(wa & wb)


def drop_unheard_all(whisper: str, phrase: str) -> str:
    """speech-to-phrase likes to add «весь/все» — keep it only if whisper heard it."""
    if re.search(r"\b(весь|все|всё)\b", normalize(whisper)):
        return phrase
    return re.sub(r"\s+", " ", re.sub(r"\b(весь|все|всё)\b", "", phrase)).strip()


async def assist_understands(session: ClientSession, text: str) -> bool:
    """Ask Assist (debug, nothing is executed) whether the sentence is a command it knows."""
    try:
        async with session.ws_connect(f"{HA_URL}/api/websocket", timeout=ClientTimeout(total=5)) as ws:
            await ws.receive_json()
            await ws.send_json({"type": "auth", "access_token": HA_TOKEN})
            if (await ws.receive_json()).get("type") != "auth_ok":
                return False
            await ws.send_json({"id": 1, "type": "conversation/agent/homeassistant/debug",
                                "sentences": [text], "language": STT_LANGUAGE})
            msg = await ws.receive_json()
    except Exception as exc:  # noqa: BLE001
        log.warning("assist debug failed: %s", exc)
        return False
    results = ((msg or {}).get("result") or {}).get("results") or [None]
    res = results[0]
    return bool(res) and not res.get("unmatched_slots")


def agree(whisper: str, phrase: str) -> bool:
    """speech-to-phrase may replace a command by a similar one («включи весь свет»):
    accept it only when it is nearly the same phrase with the same word count."""
    a, b = normalize(whisper), normalize(phrase)
    return bool(a and b) and len(a.split()) == len(b.split()) and difflib.SequenceMatcher(None, a, b).ratio() >= 0.85


VAD_FRAME = 480  # 30 ms at 16 kHz
MIN_SPEECH_FRAMES = 5
# The speaker's mic stream is ~40 dB quieter than normal speech (speech RMS
# 10–80, silence 2–4) and starts with a click: trim, detect speech relative to
# the noise floor, then boost to a normal level before recognition.
VAD_MIN = float(os.environ.get("VAD_MIN", "10"))  # speech frame RMS lower bound
VAD_FLOOR_X = float(os.environ.get("VAD_FLOOR_X", "4"))  # … and times the noise floor
VAD_SILENCE_MS = int(os.environ.get("VAD_SILENCE_MS", "900"))  # 700 cut «сколько будет… 12×7»
# speech-to-phrase first (~0.4 s): after the WAV-header fix it was right on
# 5 of 6 real commands; whisper (~2.3 s) only when it finds no command, and in
# the background for a comparison log.
PHRASE_FIRST = os.environ.get("PHRASE_FIRST", "0") == "1"
# GigaAM (wyoming, onnx-asr): ~0.2 s per command and accurate on Russian —
# the primary recogniser; whisper/speech-to-phrase only if it is unavailable.
GIGAAM = os.environ.get("GIGAAM_URI", "tcp://127.0.0.1:10301")
PHRASE_ENGINE = next((e for e in STT_ENGINES if "phrase" in e), "")
WHISPER_ENGINE = next((e for e in STT_ENGINES if "phrase" not in e), "")
BACKGROUND: set = set()
TRIM_START_MS = int(os.environ.get("TRIM_START_MS", "0"))
TARGET_PEAK = float(os.environ.get("TARGET_PEAK", "3000"))  # frame RMS after boost
MAX_GAIN = float(os.environ.get("MAX_GAIN", "400"))
OPUS_OUT = ["-c:a", "libopus", "-b:a", "32k", "-ar", "48000", "-ac", "1", "-application", "voip", "-f", "ogg", "pipe:1"]


async def ffmpeg(args, data: bytes) -> bytes:
    proc = await asyncio.create_subprocess_exec(
        "ffmpeg", "-hide_banner", "-loglevel", "error", *args,
        stdin=asyncio.subprocess.PIPE, stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE)
    out, err = await asyncio.wait_for(proc.communicate(data), 20)
    if proc.returncode != 0:
        raise RuntimeError("ffmpeg: " + err.decode(errors="replace")[-300:])
    return out


def wav_bytes(pcm: "array.array") -> bytes:
    data = pcm.tobytes()
    return (b"RIFF" + (36 + len(data)).to_bytes(4, "little") + b"WAVEfmt " + (16).to_bytes(4, "little")
            + (1).to_bytes(2, "little") + (1).to_bytes(2, "little") + (16000).to_bytes(4, "little")
            + (32000).to_bytes(4, "little") + (2).to_bytes(2, "little") + (16).to_bytes(2, "little")
            + b"data" + len(data).to_bytes(4, "little") + data)


def prepare(raw: bytes) -> tuple[bytes, dict]:
    """Raw s16le 16 kHz mono -> (boosted WAV, stats): find speech and the phrase end.
    (Earlier the ffmpeg WAV header — longer than 44 bytes, with a LIST chunk — was
    read as audio, a loud «click» that a 150 ms trim then cut together with «вы».)"""
    pcm = array.array("h")
    pcm.frombytes(raw[:len(raw) // 2 * 2])
    pcm = pcm[16 * TRIM_START_MS:]
    rms = [(sum(s * s for s in pcm[i:i + VAD_FRAME]) / VAD_FRAME) ** 0.5
           for i in range(0, len(pcm) - VAD_FRAME + 1, VAD_FRAME)]
    if not rms:
        return wav_bytes(pcm), {"frames": 0, "ended": False}
    srt = sorted(rms)
    floor = srt[len(srt) // 5]
    level = max(VAD_MIN, floor * VAD_FLOOR_X)
    speech, trailing, last = 0, 0, -1
    for i, r in enumerate(rms):
        if r >= level:
            speech, trailing, last = speech + 1, 0, i
        else:
            trailing += 1
    peak = srt[-1]
    gain = max(1.0, min(MAX_GAIN, TARGET_PEAK / max(peak, 1.0)))
    if last >= 0:
        # drop the silence after the phrase: whisper's time grows with audio length
        pcm = pcm[:min(len(pcm), (last + 1) * VAD_FRAME + 16 * 400)]
    out = array.array("h", (max(-32768, min(32767, int(s * gain))) for s in pcm))
    info = {"frames": len(rms), "floor": round(floor, 1), "level": round(level, 1), "peak": round(peak),
            "gain": round(gain, 1), "speech_frames": speech, "trailing_ms": trailing * 30,
            "ended": speech >= MIN_SPEECH_FRAMES and trailing * 30 >= VAD_SILENCE_MS}
    return wav_bytes(out), info


def save_debug(kind: str, ogg: bytes, wav: bytes, info: dict) -> None:
    if not DEBUG_DIR:
        return
    try:
        os.makedirs(DEBUG_DIR, exist_ok=True)
        stem = os.path.join(DEBUG_DIR, time.strftime("%Y%m%d-%H%M%S") + f"-{int(time.time() * 1000) % 1000:03d}-{kind}")
        with open(stem + ".ogg", "wb") as f:
            f.write(ogg)
        with open(stem + ".wav", "wb") as f:
            f.write(wav)
        with open(stem + ".json", "w") as f:
            json.dump(info, f, ensure_ascii=False)
        files = sorted(os.listdir(DEBUG_DIR))
        for old in files[:-180]:
            os.remove(os.path.join(DEBUG_DIR, old))
    except OSError as exc:
        log.warning("debug save failed: %s", exc)


async def gigaam(pcm: bytes) -> str | None:
    """Text from GigaAM, or None if the service is unavailable."""
    if not GIGAAM.startswith("tcp://"):
        return None
    host, _, port = GIGAAM[6:].rpartition(":")
    try:
        async with asyncio.timeout(6):
            async with AsyncTcpClient(host, int(port)) as client:
                await client.write_event(Transcribe(language=STT_LANGUAGE).event())
                await client.write_event(AudioStart(rate=16000, width=2, channels=1).event())
                for i in range(0, len(pcm), 3200):
                    await client.write_event(AudioChunk(rate=16000, width=2, channels=1, audio=pcm[i:i + 3200]).event())
                await client.write_event(AudioStop().event())
                while True:
                    event = await client.read_event()
                    if event is None:
                        return None
                    if Transcript.is_type(event.type):
                        return Transcript.from_event(event).text or ""
    except Exception as exc:  # noqa: BLE001
        log.warning("gigaam unavailable: %s", exc)
        return None


def authorized(request: web.Request) -> bool:
    return not SECRET or request.headers.get("Authorization") == "Bearer " + SECRET


async def stt(request: web.Request) -> web.Response:
    if not authorized(request):
        return web.Response(status=401)
    started = time.monotonic()
    ogg = await request.read()
    raw = await ffmpeg(["-i", "pipe:0", "-ar", "16000", "-ac", "1", "-f", "s16le", "pipe:1"], ogg)
    pcm_seconds = len(raw) / 32000
    final = request.query.get("final") != "0"
    wav, stats = prepare(raw)
    log.info("stt %s %d bytes ogg, %.1fs, %s", "final" if final else "poll", len(ogg), pcm_seconds, stats)
    if not final and not stats["ended"]:
        save_debug("poll", ogg, wav, {"levels": stats, "endpoint": False})
        return web.json_response({"endpoint": False, "speech": round(stats.get("speech_frames", 0) * 0.03, 2)})
    if stats.get("speech_frames", 0) < MIN_SPEECH_FRAMES:
        log.info("stt: no speech in %.1fs audio", pcm_seconds)
        save_debug("silence", ogg, wav, {"levels": stats})
        return web.json_response({"text": "", "engine": "", "endpoint": True})
    headers = {
        "Authorization": "Bearer " + HA_TOKEN,
        "X-Speech-Content": f"format=wav; codec=pcm; sample_rate=16000; bit_rate=16; channel=1; language={STT_LANGUAGE}",
    }
    session: ClientSession = request.app["http"]

    async def recognise(engine: str) -> str:
        try:
            async with session.post(f"{HA_URL}/api/stt/{engine}", data=wav, headers=headers,
                                    timeout=ClientTimeout(total=8)) as resp:
                body = await resp.json(content_type=None)
        except Exception as exc:  # noqa: BLE001
            log.warning("stt %s failed: %s", engine, exc)
            return ""
        if (body or {}).get("result") != "success":
            return ""
        return WAKE.sub("", (body or {}).get("text") or "").strip(" .,!?…")

    heard = await gigaam(wav[44:])
    if heard is not None:
        text = WAKE.sub("", heard).strip(" .,!?…")
        chosen, engine = normalize(text), "gigaam"
        if chosen and not await assist_understands(session, chosen):
            near, score = await asyncio.get_running_loop().run_in_executor(None, MATCHER.match, chosen)
            if near and near != chosen:
                log.info("match %r -> %r (%.0f)", chosen, near, score)
                chosen, engine = near, "gigaam+template"
        log.info("stt %.1fs audio: gigaam %r -> %r (%s) in %.2fs", pcm_seconds, heard, chosen, engine,
                 time.monotonic() - started)
        save_debug("final" if final else "endpoint", ogg, wav, {"levels": stats, "engine": engine, "text": chosen, "raw": heard})
        return web.json_response({"text": chosen, "engine": engine, "endpoint": True})
    if PHRASE_FIRST and PHRASE_ENGINE:
        phrase = await recognise(PHRASE_ENGINE)
        if phrase:
            # never act on an «весь/все» it may have added (whole-house lights)
            chosen = normalize(re.sub(r"\b(весь|все|всё)\b", " ", phrase))
            log.info("stt %.1fs audio: %s %r -> %r in %.2fs", pcm_seconds, PHRASE_ENGINE, phrase, chosen,
                     time.monotonic() - started)
            save_debug("final" if final else "endpoint", ogg, wav, {"levels": stats, "engine": "phrase", "text": chosen})
            if WHISPER_ENGINE:
                async def compare() -> None:
                    heard = await recognise(WHISPER_ENGINE)
                    same = normalize(heard) == chosen or agree(heard, chosen)
                    log.info("compare: phrase %r, whisper %r%s", chosen, heard, "" if same else "  <-- DIFFERENT")
                task = asyncio.create_task(compare())
                BACKGROUND.add(task)
                task.add_done_callback(BACKGROUND.discard)
            return web.json_response({"text": chosen, "engine": "phrase", "endpoint": True})
        log.info("stt: %s found no command, asking %s", PHRASE_ENGINE, WHISPER_ENGINE)
    primary, *others = STT_ENGINES
    results = await asyncio.gather(recognise(primary), *(recognise(e) for e in others))
    text, alternatives = results[0], [r for r in results[1:] if r]
    if text and HALLUCINATION.search(text):
        log.info("stt %s: discarded hallucination %r (alternatives %r)", primary, text, alternatives)
        save_debug("hallucination", ogg, wav, {"levels": stats, "engine": primary, "text": text, "alternatives": alternatives})
        if not final:
            return web.json_response({"endpoint": False})
        # never fall back to speech-to-phrase alone: it always names some command
        return web.json_response({"text": "", "engine": primary, "endpoint": True})
    if text or alternatives:
        # 1) whisper's text if Assist knows it; 2) else speech-to-phrase when it
        # shares a content word with whisper (minus an unheard «весь»); 3) else
        # whisper as is (Assist will say it did not understand).
        engine, chosen = primary, normalize(text)
        if chosen and not await assist_understands(session, chosen):
            near, score = await asyncio.get_running_loop().run_in_executor(None, MATCHER.match, chosen)
            if near and near != chosen:
                log.info("match %r -> %r (%.0f)", chosen, near, score)
                engine, chosen = "template", near
        if not (chosen and engine == "template") and not (chosen and await assist_understands(session, chosen)):
            for alt in alternatives:
                if text and (agree(text, alt) or shared_word(text, alt)):
                    engine, chosen = "phrase", normalize(drop_unheard_all(text, alt))
                    break
        if not chosen:
            return web.json_response({"text": "", "engine": "", "endpoint": True})
        log.info("stt %.1fs audio: %s %r, alternatives %r -> %r (%s) in %.2fs", pcm_seconds, primary, text,
                 alternatives, chosen, engine, time.monotonic() - started)
        save_debug("final" if final else "endpoint", ogg, wav,
                   {"levels": stats, "engine": engine, "text": chosen, "raw": text, "alternatives": alternatives})
        return web.json_response({"text": chosen, "engine": engine, "endpoint": True})
    log.info("stt: nothing recognised in %.1fs audio (%.2fs)", pcm_seconds, time.monotonic() - started)
    save_debug("none", ogg, wav, {"levels": stats})
    return web.json_response({"text": "", "engine": "", "endpoint": True})


def chime() -> list[str]:
    # Short two-tone «done» signal instead of the Alice sound library (offline).
    return ["-f", "lavfi", "-i", "sine=frequency=880:duration=0.09,apad=pad_dur=0.03",
            "-f", "lavfi", "-i", "sine=frequency=1320:duration=0.14",
            "-filter_complex", "[0][1]concat=n=2:v=0:a=1,volume=0.5,afade=t=out:st=0.2:d=0.06"]


async def tts(request: web.Request) -> web.Response:
    if not authorized(request):
        return web.Response(status=401)
    started = time.monotonic()
    text = ((await request.json()) or {}).get("text", "")
    if "<speaker audio=" in text and not MARKUP.sub("", text).strip():
        ogg = await ffmpeg(chime() + OPUS_OUT, b"")
        log.info("tts chime %d bytes", len(ogg))
        return web.Response(body=ogg, content_type="audio/ogg")
    message = re.sub(r"\s+", " ", MARKUP.sub("", text)).strip() or "Готово."
    payload = {"engine_id": TTS_ENGINE, "message": message, "language": TTS_LANGUAGE}
    if TTS_VOICE:
        payload["options"] = {"voice": TTS_VOICE}
    session: ClientSession = request.app["http"]
    auth = {"Authorization": "Bearer " + HA_TOKEN}
    async with session.post(f"{HA_URL}/api/tts_get_url", json=payload, headers=auth,
                            timeout=ClientTimeout(total=10)) as resp:
        if resp.status != 200:
            raise web.HTTPBadGateway(text=f"tts_get_url HTTP {resp.status}")
        url = (await resp.json())["url"]
    if url.startswith("/"):
        url = HA_URL + url
    async with session.get(url, headers=auth, timeout=ClientTimeout(total=15)) as resp:
        if resp.status != 200:
            raise web.HTTPBadGateway(text=f"tts audio HTTP {resp.status}")
        audio = await resp.read()
    ogg = await ffmpeg(["-i", "pipe:0"] + OPUS_OUT, audio)
    log.info("tts %r -> %d bytes in %.2fs", message, len(ogg), time.monotonic() - started)
    return web.Response(body=ogg, content_type="audio/ogg")


async def match(request: web.Request) -> web.Response:
    """Nearest known command for a recognised text (used by the bridge online too)."""
    if not authorized(request):
        return web.Response(status=401)
    text = ((await request.json()) or {}).get("text", "")
    near, score = await asyncio.get_running_loop().run_in_executor(None, MATCHER.match, text)
    if near:
        log.info("match %r -> %r (%.0f)", text, near, score)
    return web.json_response({"text": near, "score": score})


# --- choosing one speaker when several heard the wake word (like pulsar) ---
ARB_WINDOW = float(os.environ.get("ARB_WINDOW", "0.4"))   # wait for other claims, s
ARB_GROUP = float(os.environ.get("ARB_GROUP", "1.0"))     # claims this close are one utterance, s
ARB_LATE = float(os.environ.get("ARB_LATE", "2.0"))       # a claim after the decision loses, s
# per-speaker level correction in dB, e.g. "Колонка Катя=-3,Колонка Кухня=1.5"
ARB_OFFSETS = {k.strip(): float(v) for k, v in (x.split("=", 1) for x in os.environ.get("ARB_OFFSETS", "").split(",") if "=" in x)}
_arb_groups: list[dict] = []


def loudness(pcm: bytes) -> float:
    """Loudest 100 ms of the audio, dB relative to full scale."""
    a = array.array("h")
    a.frombytes(pcm[: len(pcm) // 2 * 2])
    if not a:
        return -120.0
    frame = 320  # 20 ms
    rms = []
    for i in range(0, len(a) - frame + 1, frame):
        chunk = a[i:i + frame]
        rms.append((sum(x * x for x in chunk) / frame) ** 0.5)
    if not rms:
        return -120.0
    win = 5
    best = max(sum(rms[i:i + win]) / len(rms[i:i + win]) for i in range(max(1, len(rms) - win + 1)))
    return 20 * math.log10(max(best, 1.0) / 32768)


async def arbitrate(request: web.Request) -> web.Response:
    if not authorized(request):
        return web.Response(status=401)
    station = request.query.get("station", "?")
    ogg = await request.read()
    try:
        raw = await ffmpeg(["-i", "pipe:0", "-ar", "16000", "-ac", "1", "-f", "s16le", "pipe:1"], ogg)
        level = loudness(raw) + ARB_OFFSETS.get(station, 0.0)
    except Exception as e:  # undecodable: let it answer
        log.warning("arbitrate %s: %s", station, e)
        return web.json_response({"won": True, "level": 0, "winner": station})
    now = time.monotonic()
    _arb_groups[:] = [g for g in _arb_groups if now - g["start"] < 10]
    group = next((g for g in reversed(_arb_groups) if now - g["start"] < ARB_GROUP and station not in g["claims"]), None)
    if group and group["decided"].is_set():
        if now - group["start"] < ARB_LATE:
            log.info("arbitrate %s %.1f dB: late, %s already answers", station, level, group["winner"])
            return web.json_response({"won": False, "level": level, "winner": group["winner"]})
        group = None
    if group is None:
        group = {"start": now, "claims": {}, "decided": asyncio.Event(), "winner": station}
        _arb_groups.append(group)
        group["claims"][station] = level
        await asyncio.sleep(ARB_WINDOW)
        group["winner"] = max(group["claims"], key=lambda k: group["claims"][k])
        group["decided"].set()
        if len(group["claims"]) > 1:
            log.info("arbitrate: %s", ", ".join(f"{k} {v:.1f} dB" for k, v in group["claims"].items()) + f" -> {group['winner']}")
    else:
        group["claims"][station] = level
        await group["decided"].wait()
    return web.json_response({"won": group["winner"] == station, "level": round(level, 1), "winner": group["winner"]})


async def healthz(_: web.Request) -> web.Response:
    return web.json_response({"status": "ok", "stt": STT_ENGINES, "tts": TTS_ENGINE})


WARM_EVERY = int(os.environ.get("WARM_EVERY", "240"))


async def warm_sample(session: ClientSession) -> bytes:
    """A short spoken phrase (via HA TTS) as 16 kHz WAV: whisper on silence
    hallucinates and takes 5–12 s, which would block real requests."""
    auth = {"Authorization": "Bearer " + HA_TOKEN}
    payload = {"engine_id": TTS_ENGINE, "message": "включи свет", "language": TTS_LANGUAGE}
    if TTS_VOICE:
        payload["options"] = {"voice": TTS_VOICE}
    async with session.post(f"{HA_URL}/api/tts_get_url", json=payload, headers=auth, timeout=ClientTimeout(total=15)) as resp:
        url = (await resp.json())["url"]
    if url.startswith("/"):
        url = HA_URL + url
    async with session.get(url, headers=auth, timeout=ClientTimeout(total=15)) as resp:
        audio = await resp.read()
    raw = await ffmpeg(["-i", "pipe:0", "-ar", "16000", "-ac", "1", "-f", "s16le", "pipe:1"], audio)
    pcm = array.array("h")
    pcm.frombytes(raw[:len(raw) // 2 * 2])
    return wav_bytes(pcm)


async def keep_warm(app: web.Application) -> None:
    """The server swaps: an idle whisper model answered in 8–9 s instead of 2–3,
    longer than the speaker waits. Recognise a short phrase now and then."""
    headers = {"Authorization": "Bearer " + HA_TOKEN,
               "X-Speech-Content": f"format=wav; codec=pcm; sample_rate=16000; bit_rate=16; channel=1; language={STT_LANGUAGE}"}
    sample = b""
    while True:
        try:
            if not sample:
                sample = await warm_sample(app["http"])
            started = time.monotonic()
            await gigaam(sample[44:])
            if time.monotonic() - started > 1:
                log.info("warm-up gigaam took %.1fs", time.monotonic() - started)
            for engine in STT_ENGINES:
                started = time.monotonic()
                async with app["http"].post(f"{HA_URL}/api/stt/{engine}", data=sample, headers=headers,
                                            timeout=ClientTimeout(total=30)) as resp:
                    await resp.read()
                took = time.monotonic() - started
                if took > 3:
                    log.info("warm-up %s took %.1fs (was cold)", engine, took)
        except Exception as exc:  # noqa: BLE001
            log.warning("warm-up failed: %s", exc)
        await asyncio.sleep(WARM_EVERY)


async def on_startup(app: web.Application) -> None:
    app["http"] = ClientSession()
    if WARM_EVERY > 0:
        app["warm"] = asyncio.create_task(keep_warm(app))
    asyncio.get_running_loop().run_in_executor(None, MATCHER._load)


async def on_cleanup(app: web.Application) -> None:
    if "warm" in app:
        app["warm"].cancel()
    await app["http"].close()


def main() -> None:
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
    app = web.Application(client_max_size=4 << 20)
    app.router.add_post("/stt", stt)
    app.router.add_post("/tts", tts)
    app.router.add_post("/match", match)
    app.router.add_post("/arbitrate", arbitrate)
    app.router.add_get("/healthz", healthz)
    app.on_startup.append(on_startup)
    app.on_cleanup.append(on_cleanup)
    web.run_app(app, port=PORT, access_log=None)


if __name__ == "__main__":
    main()
