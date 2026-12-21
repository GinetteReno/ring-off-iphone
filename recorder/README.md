# Clips with sound

Ring Off's recorder saves clips with `ffmpeg -c copy`, and the audio track comes out empty. This patch re-encodes just the sound and leaves the video alone. Costs about half a megabyte per minute of clip.

    docker build -t ringoff-recorder:1 recorder

From your Ring Off folder:

    docker compose -f docker-compose.yml -f /path/to/recorder/compose.recorder.yaml up -d --no-deps recorder

Clips recorded before this stay silent. To go back, leave the overlay out and recreate the recorder.

The patch checks it's editing the exact recorder.py it was written for and stops the build if not.
