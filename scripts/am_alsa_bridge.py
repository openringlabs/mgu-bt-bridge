import ctypes
import os
import sys
import threading

asound = ctypes.CDLL("libasound.so.2")
asound.snd_strerror.restype = ctypes.c_char_p
asound.snd_pcm_writei.restype = ctypes.c_long
asound.snd_pcm_readi.restype = ctypes.c_long

SND_PCM_FORMAT_S16_LE = 2
SND_PCM_ACCESS_RW_INTERLEAVED = 3
RATE = 24000
CHANNELS = 1
CHUNK_FRAMES = 72  # 3ms at 24kHz -> 24 samples @ 8kHz (exact 1x 48B SCO pkt)
CHUNK_BYTES = CHUNK_FRAMES * 2
PLAY_LATENCY_US = 30000  # 30ms playback buffer avoids jitter underruns while keeping echo tail low
CAP_LATENCY_US = 18000   # 18ms capture buffer keeps mic uplink latency low
PREFILL_FRAMES = 144     # 6ms silence prefill before playback starts

def open_pcm(name, stream, latency_us):
    pcm = ctypes.c_void_p()
    rc = asound.snd_pcm_open(ctypes.byref(pcm), name.encode(), stream, 0)
    if rc != 0:
        raise RuntimeError(f"snd_pcm_open({name})={rc}: {asound.snd_strerror(rc).decode(errors='ignore')}")
    rc = asound.snd_pcm_set_params(pcm, SND_PCM_FORMAT_S16_LE, SND_PCM_ACCESS_RW_INTERLEAVED, CHANNELS, RATE, 1, latency_us)
    if rc != 0:
        asound.snd_pcm_close(pcm)
        raise RuntimeError(f"snd_pcm_set_params({name})={rc}: {asound.snd_strerror(rc).decode(errors='ignore')}")
    return pcm

play_dev = sys.argv[1] if len(sys.argv) > 1 else "smartx:AndroidAutoVoice_CF_24_MONO"
cap_dev = sys.argv[2] if len(sys.argv) > 2 else "smartx:AndroidAutoSink_CF_24_MONO"

play_pcm = open_pcm(play_dev, 0, PLAY_LATENCY_US)
cap_pcm = open_pcm(cap_dev, 1, CAP_LATENCY_US)
stop_ev = threading.Event()
play_xruns = 0
cap_xruns = 0

sys.stderr.write(f"ALSA bridge ready play={play_dev} ({PLAY_LATENCY_US}us) cap={cap_dev} ({CAP_LATENCY_US}us)\n")
sys.stderr.flush()

def write_all_frames(pcm, data_bytes, total_frames):
    global play_xruns
    off = 0
    while off < total_frames and not stop_ev.is_set():
        w = asound.snd_pcm_writei(pcm, data_bytes[off * 2:], total_frames - off)
        if w == -32:  # -EPIPE underrun
            play_xruns += 1
            if play_xruns <= 5 or play_xruns % 25 == 0:
                sys.stderr.write(f"[ALSA-XRUN] playback underrun #{play_xruns}\n")
                sys.stderr.flush()
            asound.snd_pcm_prepare(pcm)
        elif w < 0:
            return False
        else:
            off += w
    return True

def play_loop():
    fd = sys.stdin.fileno()
    carry = b""
    prefilled = False
    while not stop_ev.is_set():
        data = os.read(fd, 1920)
        if not data:
            break
        if not prefilled:
            prefilled = True
            silence = b"\x00" * (PREFILL_FRAMES * 2)
            write_all_frames(play_pcm, silence, PREFILL_FRAMES)
        if carry:
            data = carry + data
            carry = b""
        if len(data) & 1:
            carry = data[-1:]
            data = data[:-1]
        frames = len(data) // 2
        if frames == 0:
            continue
        if not write_all_frames(play_pcm, data, frames):
            stop_ev.set()
            break
    stop_ev.set()

def cap_loop():
    global cap_xruns
    out_fd = sys.stdout.fileno()
    buf = ctypes.create_string_buffer(CHUNK_BYTES)
    while not stop_ev.is_set():
        got = asound.snd_pcm_readi(cap_pcm, buf, CHUNK_FRAMES)
        if got == -32:  # -EPIPE overrun
            cap_xruns += 1
            if cap_xruns <= 5 or cap_xruns % 25 == 0:
                sys.stderr.write(f"[ALSA-XRUN] capture overrun #{cap_xruns}\n")
                sys.stderr.flush()
            asound.snd_pcm_prepare(cap_pcm)
            continue
        if got < 0:
            stop_ev.set()
            break
        if got > 0:
            try:
                os.write(out_fd, buf.raw[:got * 2])
            except BrokenPipeError:
                stop_ev.set()
                break

t1 = threading.Thread(target=play_loop, daemon=True)
t2 = threading.Thread(target=cap_loop, daemon=True)
t1.start()
t2.start()
t1.join()
stop_ev.set()
t2.join(timeout=1.0)
asound.snd_pcm_close(play_pcm)
asound.snd_pcm_close(cap_pcm)
