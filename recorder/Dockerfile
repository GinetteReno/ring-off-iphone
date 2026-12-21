# Ring Off's recorder, pinned to the image running on the Pi on 2026-12-21.
ARG RECORDER_IMAGE=ghcr.io/m4rcelnoel/ring-off-recorder@sha256:c9bb3afc6c58214e6a9007997269c52ce9cbb2a92be730fc257e9a343ee15cb7
FROM ${RECORDER_IMAGE}
COPY patch-recorder.py /tmp/patch-recorder.py
RUN python3 /tmp/patch-recorder.py /app/recorder.py && rm /tmp/patch-recorder.py
