FROM alpine:3.25

# rttys runs as an unprivileged user. The rendered config, the database and the
# generated PKI live under /home, and the default log path is
# /var/log/rttys.log. Root owns those directories and the runtime group may
# write them, so both can: root may lack every capability (cap_drop: ALL).
RUN addgroup -g 65532 -S rttys \
 && adduser -u 65532 -S -G rttys -h /home -s /sbin/nologin rttys \
 && mkdir -p /home/database /var/log \
 && chown root:65532 /home /home/database /var/log \
 && chmod 0775 /home /home/database /var/log

WORKDIR /home

ARG TARGETARCH
COPY ./dist/rttys-linux-${TARGETARCH} /usr/bin/rttys

# The image is self-contained: the entrypoint renders /tpl/rttys.conf.tmpl from
# the environment exactly as the compose bundle does, so a deployment does not
# have to mount files out of the repository.
COPY ./docker-compose/scripts/docker-entrypoint.sh /docker-entrypoint.sh
COPY ./docker-compose/database/schema.sql /opt/rttys/schema.sql
COPY ./docker-compose/templates/rttys.conf.template /tpl/rttys.conf.tmpl
COPY ./docker-compose/templates/turnserver.conf.template /tpl/turnserver.conf.tmpl
RUN chmod 0755 /docker-entrypoint.sh

# No file capability on rttys: the kernel refuses to start such a binary, even
# as root, in a container whose capabilities exclude it. The web UI still
# listens on :443 as the runtime user, because Docker opens low ports to
# unprivileged users in a container's own network namespace.
# hadolint ignore=DL3018
RUN apk add --no-cache su-exec

# No USER: the container starts as root so the entrypoint can take over data
# that releases running as root left on the host (the database and the
# operator's certificate), then it starts rttys as 65532:65532. The bundle's
# docker-compose.yml runs its own copy of the entrypoint, and an older copy
# keeps running rttys as root, as before.

# The web UI is the only thing this container is for, and its port is
# configurable, so read the rendered config and fall back to the default.
# hadolint ignore=DL3025  # the probe needs a shell for the port lookup
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD port=$(sed -n 's/^addr-user:[[:space:]]*.*:\([0-9]\+\)$/\1/p' "${RTTYS_CONF:-/home/rttys.conf}" 2>/dev/null | head -1); \
      wget -q --no-check-certificate -O /dev/null "https://127.0.0.1:${port:-443}/" || exit 1

ENTRYPOINT ["/docker-entrypoint.sh"]
CMD ["rttys"]
