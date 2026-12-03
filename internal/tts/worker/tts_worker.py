"""Local text-to-speech worker.

Speech models are served here rather than through llama.cpp because the vocoder
or codec decoder that turns model output into a waveform only exists in the
model's own inference stack. Mirrors asr_worker.py: one model per process,
FastAPI on a loopback port, JSON in and base64 audio out.
"""

import argparse
import asyncio
import base64
import io
import json
import os
import subprocess
import sys
import threading
import time
import wave

from fastapi import FastAPI, Request
from fastapi.responses import JSONResponse, StreamingResponse

app = FastAPI()
ENGINE = None
# Generation is not safe to run twice at once and a second concurrent call
# would only contend for the same cores. Every entry point runs the model off
# the event loop but under this lock; /health never takes it, so it stays
# answerable while a long synthesis runs, while concurrent synthesis requests
# queue behind it.
ENGINE_LOCK = threading.Lock()

DEFAULT_SAMPLE_RATE = 24000
# Containers ffmpeg produces from raw PCM. wav and pcm are written directly.
FFMPEG_FORMATS = {
    "mp3": ("mp3", "libmp3lame"),
    "opus": ("opus", "libopus"),
    "flac": ("flac", "flac"),
    "aac": ("adts", "aac"),
}


def _load_config(model_dir):
    path = os.path.join(model_dir, "config.json")
    if not os.path.exists(path):
        return {}
    try:
        with open(path, "r", encoding="utf-8") as handle:
            return json.load(handle)
    except Exception:
        return {}


def _architectures(cfg):
    return [str(a) for a in (cfg.get("architectures") or [])]


def _is_voxcpm_model(model_dir):
    """VoxCPM writes a singular "architecture" field rather than the usual
    architectures list: VoxCPM2 reports "voxcpm2", VoxCPM-0.5B "voxcpm"."""
    cfg = _load_config(model_dir)
    return str(cfg.get("architecture", "")).lower().startswith("voxcpm")


def _is_kokoro_model(model_dir, model_name):
    cfg = _load_config(model_dir)
    if "istftnet" in cfg or "plbert" in cfg:
        return True
    return "kokoro" in str(model_name).lower()


def _transformers_tts_class(cfg):
    archs = " ".join(_architectures(cfg))
    for marker, cls in (
        ("VitsModel", "VitsModel"),
        ("SpeechT5ForTextToSpeech", "SpeechT5ForTextToSpeech"),
        ("BarkModel", "BarkModel"),
        ("ParlerTTSForConditionalGeneration", "ParlerTTSForConditionalGeneration"),
        ("CsmForConditionalGeneration", "CsmForConditionalGeneration"),
        ("DiaForConditionalGeneration", "DiaForConditionalGeneration"),
        ("FastSpeech2Conformer", "FastSpeech2ConformerWithHifiGan"),
    ):
        if marker in archs:
            return cls
    return None


def _is_qwen3_tts_model(model_dir):
    cfg = _load_config(model_dir)
    if str(cfg.get("model_type", "")).lower() == "qwen3_tts":
        return True
    return any("Qwen3TTS" in a for a in _architectures(cfg))


def _has_audio_span_tokens(model_dir):
    """A causal LM with a matched pair of audio span tokens emits audio codec
    tokens. Detecting it lets us explain why it cannot be synthesised rather
    than producing silence."""
    starts = ("<|start_of_audio|>", "<|begin_of_audio|>", "<|start_of_speech|>", "<|begin_of_speech|>")
    ends = ("<|end_of_audio|>", "<|end_of_speech|>")
    start = end = False
    for name in ("added_tokens.json", "special_tokens_map.json", "tokenizer_config.json"):
        path = os.path.join(model_dir, name)
        if not os.path.exists(path):
            continue
        try:
            with open(path, "r", encoding="utf-8") as handle:
                blob = handle.read().lower()
        except Exception:
            continue
        start = start or any(token in blob for token in starts)
        end = end or any(token in blob for token in ends)
    return start and end


def _device(hardware):
    hardware = (hardware or "").lower()
    if "cuda" in hardware:
        try:
            import torch
            cuda_available = bool(torch.cuda.is_available())
        except Exception:
            cuda_available = False
        if cuda_available:
            return "cuda"
        # Hardware detection decides which wheel to install, but an existing
        # venv may still hold a CPU-only torch (issue #370). Trusting the flag
        # would move models to a device that does not exist and crash the
        # worker.
        print(
            "[tts] PyTorch cannot see a CUDA device; falling back to the CPU",
            file=sys.stderr,
            flush=True,
        )
    if "mps" in hardware or "metal" in hardware:
        return "mps"
    return "cpu"


def _ffmpeg_exe():
    exe = os.getenv("CSGHUB_FFMPEG")
    if exe and os.path.exists(exe):
        return exe
    try:
        import imageio_ffmpeg

        return imageio_ffmpeg.get_ffmpeg_exe()
    except Exception:
        return "ffmpeg"


def _pcm16_bytes(samples):
    """Clamp float samples in [-1, 1] to signed 16-bit little-endian PCM."""
    import numpy as np

    array = np.asarray(samples, dtype="float32").reshape(-1)
    array = np.clip(array, -1.0, 1.0)
    return (array * 32767.0).astype("<i2").tobytes()


def _wav_bytes(pcm, sample_rate):
    buffer = io.BytesIO()
    with wave.open(buffer, "wb") as handle:
        handle.setnchannels(1)
        handle.setsampwidth(2)
        handle.setframerate(sample_rate)
        handle.writeframes(pcm)
    return buffer.getvalue()


def _ffmpeg_args(fmt, sample_rate):
    container, codec = FFMPEG_FORMATS[fmt]
    return [
        _ffmpeg_exe(), "-hide_banner", "-loglevel", "error",
        "-f", "s16le", "-ar", str(sample_rate), "-ac", "1", "-i", "pipe:0",
        "-c:a", codec, "-f", container, "pipe:1",
    ]


def _encode(pcm, sample_rate, fmt):
    if fmt == "pcm":
        return pcm
    if fmt == "wav":
        return _wav_bytes(pcm, sample_rate)
    if fmt not in FFMPEG_FORMATS:
        raise ValueError("unsupported response_format: %s" % fmt)
    proc = subprocess.run(
        _ffmpeg_args(fmt, sample_rate), input=pcm,
        stdout=subprocess.PIPE, stderr=subprocess.PIPE,
    )
    if proc.returncode != 0:
        raise RuntimeError("ffmpeg failed: %s" % proc.stderr.decode("utf-8", "replace")[:400])
    return proc.stdout


class VoxCPMEngine:
    """VoxCPM / VoxCPM2. The repository is self-contained: the audio VAE that
    turns generated latents into a waveform ships as audiovae.pth beside the
    language model.

    There are no preset voices -- the model clones from reference audio, and
    with none it produces a fresh speaker per call. The denoiser is left off
    because enabling it downloads a separate speech-enhancement model, and it
    only matters when cleaning a caller's reference audio."""

    backend = "voxcpm"
    streaming = True

    def __init__(self, model_dir, model_name, hardware):
        from voxcpm import VoxCPM

        self.model_name = model_name
        self.sample_rate = 16000
        self.voices = []
        self.model = VoxCPM(
            voxcpm_model_path=model_dir,
            enable_denoiser=False,
            device=_device(hardware),
        )

    def default_voice(self):
        return ""

    def iter_pcm(self, text, voice, speed, instruct=None):
        # normalize=True keeps numbers and punctuation stable, matching the
        # reference implementation's recommendation for mixed-language text.
        for chunk in self.model.generate_streaming(text=text, normalize=True):
            if chunk is None:
                continue
            yield _pcm16_bytes(chunk)


class KokoroEngine:
    """Kokoro ships its own weights, config and voice files, so it needs nothing
    beyond the kokoro package."""

    backend = "kokoro"
    streaming = True

    def __init__(self, model_dir, model_name, hardware):
        from kokoro import KModel, KPipeline

        self.model_dir = model_dir
        weights = None
        for candidate in sorted(os.listdir(model_dir)):
            if candidate.endswith(".pth"):
                weights = os.path.join(model_dir, candidate)
                break
        if weights is None:
            raise RuntimeError("no .pth weights found in %s" % model_dir)
        self.sample_rate = 24000
        self.model = KModel(
            config=os.path.join(model_dir, "config.json"), model=weights,
        ).to(_device(hardware)).eval()
        self._pipelines = {}
        self._KPipeline = KPipeline
        self.voices = self._discover_voices()

    def _discover_voices(self):
        voices = []
        voice_dir = os.path.join(self.model_dir, "voices")
        if os.path.isdir(voice_dir):
            for entry in sorted(os.listdir(voice_dir)):
                if not entry.endswith(".pt"):
                    continue
                vid = entry[:-3]
                voices.append({
                    "id": vid,
                    "language": self._language_of(vid),
                    "gender": {"f": "female", "m": "male"}.get(vid[1:2], ""),
                })
        return voices

    @staticmethod
    def _language_of(voice_id):
        # Kokoro voice ids are prefixed with a language letter, e.g. zf_xiaobei.
        return {
            "a": "en-US", "b": "en-GB", "z": "zh", "j": "ja",
            "e": "es", "f": "fr", "h": "hi", "i": "it", "p": "pt-BR",
        }.get(voice_id[:1], "")

    def _pipeline(self, voice):
        lang = (voice or "a")[:1]
        if lang not in self._pipelines:
            self._pipelines[lang] = self._KPipeline(
                lang_code=lang, model=self.model, repo_id=None,
            )
        return self._pipelines[lang]

    def default_voice(self):
        return self.voices[0]["id"] if self.voices else "af_heart"

    def iter_pcm(self, text, voice, speed, instruct=None):
        voice = voice or self.default_voice()
        pipeline = self._pipeline(voice)
        voice_path = os.path.join(self.model_dir, "voices", voice + ".pt")
        if not os.path.exists(voice_path):
            raise ValueError("unknown voice: %s" % voice)
        for result in pipeline(text, voice=voice_path, speed=speed):
            audio = getattr(result, "audio", None)
            if audio is None and isinstance(result, (tuple, list)):
                audio = result[-1]
            if audio is None:
                continue
            if hasattr(audio, "detach"):
                audio = audio.detach().cpu().numpy()
            yield _pcm16_bytes(audio)


class QwenTTSEngine:
    """Official Qwen3-TTS. The repository is self-contained: the codec that turns
    generated tokens into a waveform ships inside it as speech_tokenizer/, so no
    second download is needed.

    Preset speakers come from config.talker_config.spk_id rather than a
    hard-coded list, so every variant reports its own set."""

    backend = "qwen3-tts"
    # generate_* returns the whole waveform, so audio is produced in one piece.
    streaming = False

    def __init__(self, model_dir, model_name, hardware):
        import torch
        from qwen_tts import Qwen3TTSModel

        self._read_voices(model_dir, model_name)
        device = _device(hardware)
        dtype = torch.float32 if device == "cpu" else torch.bfloat16
        self.model = Qwen3TTSModel.from_pretrained(model_dir, device_map=device, dtype=dtype)

    def _read_voices(self, model_dir, model_name):
        cfg = _load_config(model_dir)
        talker = cfg.get("talker_config") or {}
        self.spk_ids = list((talker.get("spk_id") or {}).keys())
        self.dialects = talker.get("spk_is_dialect") or {}
        self.model_type = str(cfg.get("tts_model_type") or "").lower()
        self.model_name = model_name
        self.sample_rate = 24000
        self.voices = [
            {
                "id": self._display(spk),
                "language": self._language_of(spk),
                "label": self._label_of(spk),
            }
            for spk in self.spk_ids
        ]

    @staticmethod
    def _display(spk):
        # config stores lower case ids; the model card presents them capitalised
        # (Uncle_Fu, Ono_Anna), and the model accepts either.
        return "_".join(part.capitalize() for part in spk.split("_"))

    def _language_of(self, spk):
        dialect = self.dialects.get(spk)
        if isinstance(dialect, str) and dialect:
            return "zh-" + dialect.replace("_dialect", "")
        return ""

    def _label_of(self, spk):
        dialect = self.dialects.get(spk)
        if isinstance(dialect, str) and dialect:
            return dialect.replace("_", " ")
        return ""

    def default_voice(self):
        return self._display(self.spk_ids[0]) if self.spk_ids else ""

    def _speaker(self, voice):
        """Resolve the requested voice to a speaker the checkpoint has."""
        if self.model_type != "custom_voice" or not self.spk_ids:
            raise ValueError(
                "model %s is a Qwen3-TTS voice-cloning checkpoint, which needs reference "
                "audio rather than a preset voice; use a CustomVoice checkpoint for "
                "/v1/audio/speech" % self.model_name
            )
        voice = voice or self.default_voice()
        if voice.lower() not in {spk.lower() for spk in self.spk_ids}:
            raise ValueError(
                "unknown voice: %s (available: %s)"
                % (voice, ", ".join(self._display(s) for s in self.spk_ids))
            )
        return voice

    def iter_pcm(self, text, voice, speed, instruct=None):
        kwargs = {"text": text, "speaker": self._speaker(voice)}
        if instruct:
            kwargs["instruct"] = instruct
        wavs, _ = self.model.generate_custom_voice(**kwargs)
        yield _pcm16_bytes(wavs[0])


# How much audio the MLX backend accumulates before handing a chunk on. Smaller
# is heard sooner; this is a little over one frame of the codec.
_MLX_STREAM_INTERVAL = 0.3


class QwenTTSMLXEngine(QwenTTSEngine):
    """Qwen3-TTS through Apple's MLX, for Apple Silicon.

    Same checkpoint, same voices, same voice validation as the PyTorch engine;
    only the runtime differs. It streams for real: audio leaves as the codec
    decodes it rather than after the whole clip is done, so the first packet
    costs a fraction of a second whatever the length of the text. Measured on an
    M-series machine against the PyTorch engine on the same checkpoint: 0.12s to
    first audio against 1.65s, real-time factor 0.5 against 2.6, load 1s
    against 4.5s."""

    backend = "qwen3-tts-mlx"
    streaming = True

    def __init__(self, model_dir, model_name, hardware):
        from mlx_audio.tts.utils import load_model

        self._read_voices(model_dir, model_name)
        # The loader takes the original checkpoint directory as it is; no
        # converted weights are downloaded.
        self.model = load_model(model_dir)

    def iter_pcm(self, text, voice, speed, instruct=None):
        import numpy as np

        kwargs = {
            "text": text,
            "speaker": self._speaker(voice),
            "stream": True,
            "streaming_interval": _MLX_STREAM_INTERVAL,
        }
        if instruct:
            kwargs["instruct"] = instruct
        for result in self.model.generate_custom_voice(**kwargs):
            audio = np.asarray(result.audio, dtype="float32").reshape(-1)
            if audio.size:
                yield _pcm16_bytes(audio)


class TransformersEngine:
    """Models whose whole pipeline, vocoder included, is implemented in
    transformers."""

    backend = "transformers"
    streaming = False

    def __init__(self, model_dir, model_name, hardware, class_name):
        import transformers

        self.model_dir = model_dir
        self.class_name = class_name
        self.device = _device(hardware)
        self.processor = transformers.AutoProcessor.from_pretrained(model_dir)
        self.model = getattr(transformers, class_name).from_pretrained(model_dir).to(self.device).eval()
        self.sample_rate = int(
            getattr(getattr(self.model, "config", None), "sampling_rate", 0)
            or getattr(self.processor, "sampling_rate", 0)
            or DEFAULT_SAMPLE_RATE
        )
        self.voices = []

    def default_voice(self):
        return ""

    def iter_pcm(self, text, voice, speed, instruct=None):
        import torch

        inputs = self.processor(text=text, return_tensors="pt").to(self.device)
        with torch.no_grad():
            output = self.model(**inputs) if self.class_name == "VitsModel" else self.model.generate(**inputs)
        waveform = getattr(output, "waveform", output)
        if hasattr(waveform, "detach"):
            waveform = waveform.detach().cpu().numpy()
        yield _pcm16_bytes(waveform)


def _qwen3_engine(model_dir, model_name, hardware):
    """Pick the Qwen3-TTS runtime.

    CSGHUB_TTS_QWEN3_RUNTIME is "auto" (MLX where it is installed and the
    machine has Metal, else PyTorch), "mlx" or "torch". In auto mode a failure
    to bring MLX up falls back to PyTorch rather than failing the load: the
    overlay may be half-installed, and a slower voice beats no voice."""
    import importlib.util

    runtime = (os.getenv("CSGHUB_TTS_QWEN3_RUNTIME") or "auto").strip().lower()
    want_mlx = runtime == "mlx" or (
        runtime == "auto"
        and _device(hardware) == "mps"
        and importlib.util.find_spec("mlx_audio") is not None
    )
    if want_mlx:
        try:
            return QwenTTSMLXEngine(model_dir, model_name, hardware)
        except Exception as exc:
            if runtime == "mlx":
                raise
            print(f"TTS worker mlx runtime unavailable, using torch: {exc}", file=sys.stderr, flush=True)
    return QwenTTSEngine(model_dir, model_name, hardware)


def load_engine(model_dir, model_name, hardware):
    cfg = _load_config(model_dir)
    if _is_qwen3_tts_model(model_dir):
        return _qwen3_engine(model_dir, model_name, hardware)
    if _is_voxcpm_model(model_dir):
        return VoxCPMEngine(model_dir, model_name, hardware)
    if _is_kokoro_model(model_dir, model_name):
        return KokoroEngine(model_dir, model_name, hardware)
    class_name = _transformers_tts_class(cfg)
    if class_name:
        return TransformersEngine(model_dir, model_name, hardware, class_name)
    if _has_audio_span_tokens(model_dir):
        raise RuntimeError(
            "model %s generates audio codec tokens but ships no codec decoder, and the "
            "repository does not record which codec produced them; audio cannot be "
            "reconstructed from its output" % model_name
        )
    raise RuntimeError("unsupported text-to-speech model: %s" % model_name)


def _env_int(name, default):
    """Read a positive integer setting, falling back on anything unusable."""
    try:
        value = int(os.getenv(name, ""))
    except ValueError:
        return default
    return value if value > 0 else default


# Sentence enders for both scripts. Splitting on them lets a backend that
# produces a whole clip per call still deliver audio early: each sentence is
# synthesised in turn and streamed as it finishes, so the first packet costs one
# sentence rather than the whole text.
_SENTENCE_END = "。！？!?;；." + chr(10)
# Six is tuned for Chinese, where a sentence runs about eight characters and a
# larger floor merges several of them into one synthesis call. English sentences
# are longer, so the floor rarely binds there.
_STREAM_CHUNK_MIN = 6
_STREAM_CHUNK_MAX = 120
# Ceiling for the opening chunk only. The backends generate a whole chunk before
# emitting anything, so time to first audio is the cost of this much text and
# nothing else; the rest of the sentence follows while it plays. Measured on an
# Apple MPS box running Qwen3-TTS, time to first audio came out linear in this
# number at about a quarter of a second per character -- 6 characters took 1.65s
# and 24 took 6.00s -- so the ceiling is the whole lever, and it is tunable
# because the slope belongs to the machine and not to the text.
_STREAM_FIRST_CHUNK_MAX = _env_int("CSGHUB_TTS_STREAM_FIRST_CHUNK_CHARS", 6)
# The opening chunk alone may fall below _STREAM_CHUNK_MIN. That floor exists
# because a synthesis call has a fixed cost and a stray "好。" is not worth one;
# but the fixed cost measured about 0.2s against roughly 0.25s per character, so
# for the first chunk -- and only the first, where every character is silence the
# caller is sitting through -- an opening interjection is worth its own call.
_STREAM_FIRST_CHUNK_MIN = 2


def _split_for_streaming(text, min_len=_STREAM_CHUNK_MIN, max_len=_STREAM_CHUNK_MAX, shorten_first=True):
    """Split text at sentence boundaries into chunks of roughly min_len..max_len.

    Chunks shorter than min_len are merged forward so a stray "好。" does not
    become its own synthesis call, and a sentence longer than max_len is cut at
    the last comma before the limit, or bluntly if it has none. shorten_first
    caps the opening chunk as well; a backend that streams within a chunk has no
    use for that, and the cut only costs it intonation."""
    chunks, current = [], ""
    for char in text:
        current += char
        if char in _SENTENCE_END and len(current.strip()) >= min_len:
            chunks.append(current.strip())
            current = ""
        elif len(current) >= max_len:
            cut = max((current.rfind(c) for c in "，,、 "), default=-1)
            if cut < min_len:
                cut = len(current) - 1
            chunks.append(current[: cut + 1].strip())
            current = current[cut + 1 :]
    if current.strip():
        if chunks and len(current.strip()) < min_len:
            chunks[-1] += current.strip()
        else:
            chunks.append(current.strip())
    chunks = [c for c in chunks if c]
    return _shorten_first_chunk(chunks, min_len) if shorten_first else chunks


def _shorten_first_chunk(chunks, min_len):
    """Cap the opening chunk so the first packet costs less.

    Time to first audio is one synthesis call, so a long opening sentence is
    heard as a long silence. A clause boundary is preferred, since that is where
    a speaker would pause anyway; but when the opening has no comma in reach the
    chunk is still cut at the ceiling. Landing a syllable early is a seam inside
    one breath, while leaving it whole is several seconds of dead air on a
    machine whose model runs slower than real time -- and that machine is the
    only one where this branch is reached at all."""
    if not chunks or len(chunks[0]) <= _STREAM_FIRST_CHUNK_MAX:
        return chunks
    head = chunks[0]
    # The cut may land no later than the ceiling, and no later than leaves the
    # tail a phrase of its own: a head of thirteen with a ceiling of twelve is
    # cut at seven, not left whole for the sake of a one-character remainder.
    limit = min(_STREAM_FIRST_CHUNK_MAX, len(head) - min_len)
    if limit < _STREAM_FIRST_CHUNK_MIN:
        return chunks
    # The earliest usable comma, not the latest: the point is to start speaking
    # sooner, and every extra character in the opening chunk is silence first.
    for cut, char in enumerate(head[:limit]):
        if char in "，,、;；" and cut + 1 >= _STREAM_FIRST_CHUNK_MIN:
            return [head[: cut + 1].strip(), head[cut + 1 :].strip()] + chunks[1:]
    return [head[:limit].strip(), head[limit:].strip()] + chunks[1:]


def _env_bool(name, default=False):
    value = os.getenv(name)
    if value is None:
        return default
    return value.lower() in {"1", "true", "yes", "on"}


def _iter_segment_pcm(segments, voice, speed, instruct):
    """Synthesise each segment in turn and stream the chunks out.

    The request holds the model lock for its entire synthesis. The streaming
    backends -- the MLX Qwen3-TTS runtime in particular -- generate from state
    kept on the shared model object, so two requests interleaving their next()
    calls corrupt each other and each ends truncated. /health never takes this
    lock, so it stays answerable while a long synthesis runs, and the
    non-streaming path already holds the lock for the whole synthesis."""
    with ENGINE_LOCK:
        for segment in segments:
            chunks = ENGINE.iter_pcm(segment, voice, speed, instruct)
            while True:
                try:
                    chunk = next(chunks)
                except StopIteration:
                    break
                yield chunk


def _log_ttfb(route, segments, started):
    print(
        f"TTS worker {route} ttfb={time.monotonic() - started:.2f}s "
        f"first_chunk_chars={len(segments[0])} segments={len(segments)} "
        f"chars={sum(len(s) for s in segments)}",
        flush=True,
    )


def _log_synthesis(route, text, pcm, rate, started):
    elapsed = time.monotonic() - started
    audio_seconds = len(pcm) / 2.0 / float(rate or DEFAULT_SAMPLE_RATE)
    rtf = elapsed / audio_seconds if audio_seconds > 0 else 0.0
    print(
        f"TTS worker {route} chars={len(text)} audio={audio_seconds:.2f}s "
        f"generate={elapsed:.2f}s rtf={rtf:.2f}",
        flush=True,
    )


def _request_params(payload, engine):
    text = (payload.get("input") or "").strip()
    if not text:
        raise ValueError("input is required")
    fmt = (payload.get("response_format") or "mp3").lower()
    if fmt not in FFMPEG_FORMATS and fmt not in ("wav", "pcm"):
        raise ValueError("unsupported response_format: %s" % fmt)
    speed = payload.get("speed")
    speed = 1.0 if speed in (None, 0) else float(speed)
    if not 0.25 <= speed <= 4.0:
        raise ValueError("speed must be between 0.25 and 4.0")
    rate = int(payload.get("sample_rate") or 0) or engine.sample_rate
    # instructions are style guidance; backends that cannot use them ignore it.
    instruct = (payload.get("instructions") or "").strip() or None
    return text, payload.get("voice") or "", fmt, speed, rate, instruct


@app.get("/health")
async def health():
    if ENGINE is None:
        return JSONResponse({"error": "engine not loaded"}, status_code=503)
    return {
        "sample_rate": ENGINE.sample_rate,
        "streaming": ENGINE.streaming,
        "backend": ENGINE.backend,
        "voices": getattr(ENGINE, "voices", []),
    }


def _synthesize_locked(text, voice, speed, instruct):
    with ENGINE_LOCK:
        return b"".join(ENGINE.iter_pcm(text, voice, speed, instruct))


@app.post("/speak")
async def speak(request: Request):
    payload = await request.json()
    try:
        text, voice, fmt, speed, rate, instruct = _request_params(payload, ENGINE)
    except ValueError as exc:
        return JSONResponse({"error": str(exc)}, status_code=400)
    started = time.monotonic()
    try:
        # Off the event loop: synthesis of a paragraph runs for seconds, and
        # doing it here would stall /health and any streaming response that a
        # realtime session is relying on.
        pcm = await asyncio.to_thread(_synthesize_locked, text, voice, speed, instruct)
        data = _encode(pcm, rate, fmt)
    except ValueError as exc:
        return JSONResponse({"error": str(exc)}, status_code=400)
    except Exception as exc:  # surfaced to the client as a 500 with the reason
        return JSONResponse({"error": str(exc)}, status_code=500)
    _log_synthesis("speak", text, pcm, rate, started)
    return {
        "audio": base64.b64encode(data).decode("ascii"),
        "format": fmt,
        "sample_rate": rate,
    }


@app.post("/speak_stream")
async def speak_stream(request: Request):
    payload = await request.json()
    try:
        text, voice, fmt, speed, rate, instruct = _request_params(payload, ENGINE)
    except ValueError as exc:
        return JSONResponse({"error": str(exc)}, status_code=400)

    def frame(audio=b"", done=False, error=None):
        body = {"done": done}
        if audio:
            body["audio"] = base64.b64encode(audio).decode("ascii")
        if error:
            body["error"] = error
        return json.dumps(body) + "\n"

    def generate():
        # Raw containers are emitted as they are produced. Compressed containers
        # are piped through one long-lived ffmpeg so the client receives a single
        # continuous stream rather than concatenated files.
        # Every backend is fed sentence by sentence, including those that yield
        # within a call: Kokoro reports streaming yet returned a single chunk for
        # five sentences, and Qwen3-TTS has no streaming generation at all.
        # Splitting makes the first packet cost one sentence rather than the
        # whole text, and it is what lets a cancel arrive mid-generation.
        #
        # Only the streaming path does this. A plain request still synthesises
        # the text whole, which keeps intonation across sentence boundaries.
        segments = _split_for_streaming(text, shorten_first=not ENGINE.streaming) or [text]
        started = time.monotonic()

        try:
            if fmt in ("pcm", "wav"):
                first = True
                for pcm in _iter_segment_pcm(segments, voice, speed, instruct):
                    if first:
                        _log_ttfb("speak_stream", segments, started)
                    if fmt == "wav" and first:
                        # Only the first frame carries a header; the rest are
                        # raw samples appended to that stream.
                        yield frame(_wav_bytes(pcm, rate))
                        first = False
                    else:
                        first = False
                        yield frame(pcm)
                yield frame(done=True)
                return
            proc = subprocess.Popen(
                _ffmpeg_args(fmt, rate),
                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            )
            # Feed ffmpeg from a thread so encoded bytes can be read out while
            # synthesis is still running. Writing everything first and only then
            # reading serialises the two, which made the first byte arrive no
            # earlier than the last: the response was chunked but delivered
            # nothing until the whole clip had been generated.
            feed_error = []

            def feed():
                try:
                    first = True
                    for pcm in _iter_segment_pcm(segments, voice, speed, instruct):
                        if first:
                            _log_ttfb("speak_stream", segments, started)
                            first = False
                        proc.stdin.write(pcm)
                        proc.stdin.flush()
                except Exception as exc:  # reported once the stream drains
                    feed_error.append(str(exc))
                finally:
                    try:
                        proc.stdin.close()
                    except Exception:
                        pass

            writer = threading.Thread(target=feed, daemon=True)
            writer.start()
            try:
                while True:
                    # read1 returns as soon as any data is available, where read
                    # would block for the full request size.
                    block = proc.stdout.read1(8192)
                    if not block:
                        break
                    yield frame(block)
            finally:
                writer.join()
                proc.wait()
            if feed_error:
                yield frame(error=feed_error[0])
                return
            if proc.returncode != 0:
                yield frame(error="ffmpeg failed: %s" % proc.stderr.read().decode("utf-8", "replace")[:400])
                return
            yield frame(done=True)
        except Exception as exc:
            yield frame(error=str(exc))

    return StreamingResponse(generate(), media_type="application/x-ndjson")


def _warm_up(engine):
    """Synthesise one short throwaway phrase before reporting ready.

    The first generation on a freshly loaded backend costs several times what
    the ones after it do, because graph construction and kernel compilation all
    land on it. Paying it here keeps it out of the first thing a caller hears."""
    if not _env_bool("CSGHUB_TTS_WARMUP", True):
        return 0.0
    started = time.monotonic()
    try:
        voice = engine.default_voice() if hasattr(engine, "default_voice") else ""
        for _ in engine.iter_pcm("你好。", voice, 1.0, None):
            break
    except Exception as exc:
        # Warming up is an optimisation; a backend that refuses this phrase
        # still serves real requests.
        print(f"TTS worker warmup skipped: {exc}", file=sys.stderr)
    return time.monotonic() - started


def main():
    global ENGINE
    parser = argparse.ArgumentParser()
    parser.add_argument("--model-dir", required=True)
    parser.add_argument("--model-name", required=True)
    parser.add_argument("--port", type=int, required=True)
    parser.add_argument("--hardware", default="cpu")
    args = parser.parse_args()

    started = time.monotonic()
    ENGINE = load_engine(args.model_dir, args.model_name, args.hardware)
    loaded = time.monotonic()
    warmed = _warm_up(ENGINE)
    print(
        f"TTS worker ready model={args.model_name} backend={ENGINE.backend} "
        f"port={args.port} pid={os.getpid()} load={loaded - started:.2f}s "
        f"warmup={warmed:.2f}s",
        flush=True,
    )

    import uvicorn

    uvicorn.run(app, host="127.0.0.1", port=args.port, log_level="warning")


if __name__ == "__main__":
    main()
