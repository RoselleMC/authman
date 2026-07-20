# Authman CDN

The CDN agent persistently mirrors resource-pack assets from Authman Core and serves only Core-signed, short-lived player downloads.

Create a CDN node in the Core panel, then start the container with only these required values:

```sh
AUTHMAN_CORE_URL=https://auth.example.com \
AUTHMAN_NODE_TOKEN=the-one-time-node-token \
docker compose -f compose.cdn.yml up -d
```

Core centrally supplies the public URL, geographic scope, heartbeat and sync intervals, concurrency limit, aggregate bandwidth limit, and per-transfer bandwidth limit. Cache data and unsent delivery events persist in the `cdn-data` volume.
