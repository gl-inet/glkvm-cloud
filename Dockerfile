FROM alpine:3.25
WORKDIR /home

ARG TARGETARCH
COPY ./dist/rttys-linux-${TARGETARCH} /usr/bin/rttys

ENTRYPOINT ["/usr/bin/rttys"]
