ARG RING_MQTT_IMAGE=tsightler/ring-mqtt@sha256:9f283c00a65d5701f8970b1f7d884f970a71e43681fd60afc3b350ddc63da147
FROM ${RING_MQTT_IMAGE}
WORKDIR /app/ring-mqtt
COPY patch-worker.mjs worker.mjs media.mjs fixture.mjs ./intercom/
RUN node intercom/patch-worker.mjs
