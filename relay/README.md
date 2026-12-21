# Push relay

A small Go server that gets Ring Off's alerts onto your phones. Ring Off says "Motion detected at camera a1b2c3", the relay swaps in the camera's name and passes it on: to Android phones over a connection they keep open, to iPhones through Apple.

## Start it

Put these next to your Ring Off compose file. A `.env` works.

    RELAY_SOURCE_DIR=/path/to/this/folder
    PUBLISH_KEY=...

`openssl rand -hex 32` makes a good PUBLISH_KEY.

From your Ring Off folder:

    docker compose -f docker-compose.yml -f /path/to/relay/compose.override.yaml up -d --build push-relay

In Ring Off's settings, set the notification URL to `http://push-relay:8787/notify/YOUR_PUBLISH_KEY`.

## Android

On the HTTPS site your phone uses, send `/v1/alerts` to the relay. In Caddy:

    @alerts {
        method GET
        path /v1/alerts
    }
    reverse_proxy @alerts 127.0.0.1:8787

Turn on Alerts in the app. That's all of it.

## iPhone

iPhones only take alerts from Apple, so this part needs a push key (.p8) from your Apple developer account. [Apple's steps are here](https://developer.apple.com/help/account/keys/create-a-private-key/); tick Apple Push Notifications service when you make it.

Add to the `.env`:

    APNS_P8_PATH=/path/to/AuthKey.p8
    APNS_KEY_ID=...
    APNS_TEAM_ID=...
    APNS_BUNDLE_ID=...

The key file has to be readable by uid 10001. Start the relay with one more file:

    docker compose -f docker-compose.yml -f /path/to/relay/compose.override.yaml -f /path/to/relay/compose.apple.yaml up -d --build push-relay

And send `/v1/device` to the relay too:

    @device {
        method HEAD PUT DELETE
        path /v1/device
    }
    reverse_proxy @device 127.0.0.1:8787

Sign in on the phone, allow notifications, ring the bell.

## Good to know

Already on ntfy? Keep it. Put the topic URL in a file, point `NTFY_TOPIC_HOST_FILE` at it and add `-f /path/to/relay/compose.ntfy.yaml`. The relay listens in and forwards.

One iPhone at a time: the last one to sign in gets the alerts. Any number of Android phones.

Ring Off needs a password. The relay checks your Ring Off session before it trusts a phone.

Camera names show up after you've opened the app once. Until then you get the ID.

Works with Xcode builds and TestFlight.
