"""Stands in for the laptop's audio helper in end-to-end tests: while told to
record it hears the PCM file named by RA_E2E_SPEECH, then silence, or without
one a loud steady sound; what it plays goes to the file its
argument names, and when it opened the microphone to that name with .opened."""
import array
import os
import struct
import sys
import threading
import time

out, played = sys.stdout.buffer, open(sys.argv[1], "ab", buffering=0)
recording = threading.Event()
SOUND = array.array("h", [12000] * 480).tobytes()


def chunks():
    path = os.environ.get("RA_E2E_SPEECH")
    if path:
        with open(path, "rb") as speech:
            while chunk := speech.read(len(SOUND)):
                yield chunk
    while True:
        yield bytes(len(SOUND)) if path else SOUND


def hear():
    due = time.monotonic()
    for chunk in chunks():
        if not recording.is_set():
            recording.wait()
            due = time.monotonic()
        out.write(b"a" + struct.pack(">H", len(chunk)) + chunk)
        out.flush()
        # As a microphone does, in real time however long the rest takes.
        due += 0.02
        time.sleep(max(0, due - time.monotonic()))


threading.Thread(target=hear, daemon=True).start()
while True:
    head = sys.stdin.buffer.read(3)
    if len(head) < 3:
        break
    payload = sys.stdin.buffer.read(struct.unpack(">H", head[1:])[0])
    if head[:1] == b"a":
        played.write(payload)
    elif payload[0] & 1:
        with open(sys.argv[1] + ".opened", "a") as log:
            log.write(f"{time.time():.3f}\n")
        recording.set()
    else:
        recording.clear()
