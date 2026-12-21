"""Make Ring Off's recorder keep the visitor's sound in saved clips.

The upstream recorder copies every stream with `-c copy`. ffmpeg's RTP
depacketizer hands over ring-mqtt's AAC packets without the keyframe flag, and
a stream copy writes nothing for a stream until it sees a keyframe, so the
audio track stays empty and every clip is video only. Encoding the sound once
more (AAC, the format AVPlayer and browsers expect in MP4) keeps it; the video
is still copied.

The build fails unless /app/recorder.py is the exact upstream version this
change was written for.
"""
import hashlib
import sys
from pathlib import Path

EXPECTED_SHA256 = "73a9b2e1e249648ca54ee8a17498bccc790cc07872185fda2ee04c77c7717321"
BEFORE = '        "-c", "copy",\n'
AFTER = (
    '        # A stream copy of ring-mqtt\'s AAC writes nothing: its RTP packets carry\n'
    '        # no keyframe flag. Encode the (mono) doorbell microphone once more.\n'
    '        "-c:v", "copy",\n'
    '        "-c:a", "aac", "-ac", "1", "-b:a", "64k",\n'
)

path = Path(sys.argv[1] if len(sys.argv) > 1 else "/app/recorder.py")
source = path.read_bytes()
digest = hashlib.sha256(source).hexdigest()
if digest != EXPECTED_SHA256:
    sys.exit(f"{path} is not the recorder.py this patch was written for "
             f"(sha256 {digest}). Check the upstream change before rebuilding.")
text = source.decode("utf-8")
if text.count(BEFORE) != 1:
    sys.exit(f"{path}: expected exactly one '-c copy' argument line.")
path.write_text(text.replace(BEFORE, AFTER), encoding="utf-8")
print(f"{path}: clips now keep their sound")
