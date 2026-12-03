# The guest's userland. Add packages you want in every VM here.
FROM python:3.12-slim

RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl git procps \
 && rm -rf /var/lib/apt/lists/*

COPY dupe-agent /usr/local/bin/dupe-agent
