# Talk

Ring Off reaches the doorbell through ring-mqtt. This builds a ring-mqtt 5.9.3 image with two small changes:

- a local socket, so the relay can pass your voice to the doorbell and the visitor's voice back
- ffmpeg waits half a second for late video packets instead of a tenth, so frames stop arriving in pieces

You need the [relay](../relay/) running first.

Build it and let it test itself:

    docker build -t ringoff-intercom-mqtt:5.9.3-3 intercom
    docker run --rm --network none --entrypoint node ringoff-intercom-mqtt:5.9.3-3 /app/ring-mqtt/intercom/fixture.mjs

Make the folder the two containers share:

    install -d -o root -g 10001 -m 2750 /opt/ringoff-push/intercom-sockets

Add `compose.ring-mqtt.yaml` to your Ring Off stack and `compose.relay.yaml` to the relay, then recreate both.

Last, send intercom calls to the relay. In Caddy, before the dashboard:

    @intercom {
        method GET
        path /v1/intercom/*
    }
    reverse_proxy @intercom 127.0.0.1:8787

Open a camera, tap Talk, say hi.

If a call goes nowhere, `docker logs ring-mqtt | grep Intercom:` shows how far it got.

The patch refuses to build against any other ring-mqtt version. That's on purpose.
