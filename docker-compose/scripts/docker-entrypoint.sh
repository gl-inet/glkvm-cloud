#!/bin/sh
set -e

# -------- GLKVM access IP resolver (IPv4) --------
resolve_glkvm_access_ip() {
  # 1) Prefer user-provided env
  if [ -n "${GLKVM_ACCESS_IP:-}" ]; then
    echo "${GLKVM_ACCESS_IP}"
    return 0
  fi

  is_ipv4() { echo "$1" | grep -Eq '^[0-9]{1,3}(\.[0-9]{1,3}){3}$'; }
  try_cmd() {
    val="$("$@" 2>/dev/null | tr -d '\r\n')"
    if is_ipv4 "$val"; then
      echo "$val"; return 0
    fi
    return 1
  }

  # 2) Best-effort auto-detection from multiple sources
  if command -v wget >/dev/null 2>&1; then
    try_cmd wget -qO- --timeout=3 https://api.ipify.org && return 0
    try_cmd wget -qO- --timeout=3 https://ifconfig.me && return 0
  fi
  if command -v curl >/dev/null 2>&1; then
    try_cmd curl -fsS --max-time 3 https://api.ipify.org && return 0
    try_cmd curl -fsS --max-time 3 https://ifconfig.me && return 0
  fi
  if command -v dig >/dev/null 2>&1; then
    try_cmd sh -c "dig +short -4 myip.opendns.com @resolver1.opendns.com" && return 0
  fi

  # 3) Fallback
  echo "127.0.0.1"
}

# -------- Minimal template renderer ({{KEY}}) --------
render() {
  in="$1"; out="$2"; shift 2
  cp "$in" "$out"
  for key in "$@"; do
    val="$(printenv "$key" || true)"
    # Special-case: GLKVM_ACCESS_IP prefers env, else auto-detect once
    if [ "$key" = "GLKVM_ACCESS_IP" ] && [ -z "$val" ]; then
      val="$(resolve_glkvm_access_ip)"
    fi
    # Escape '/' and '&' for sed
    esc=$(printf '%s' "$val" | sed -e 's/[\/&]/\\&/g')
    sed -i "s/{{${key}}}/${esc}/g" "$out"
  done
}

# -------- Runtime user for rttys --------
# The container starts as root and runs rttys as this user. Where that cannot
# work, rttys keeps running as root, as releases before v3.2 did.
RUN_AS="65532:65532"
WEB_CERT_COPY=/run/rttys/certificate

# can_drop_privileges reports whether rttys can start as $RUN_AS here.
can_drop_privileges() {
  command -v su-exec >/dev/null 2>&1 || return 1   # an image older than v3.2
  su-exec "$RUN_AS" true 2>/dev/null || return 1    # setuid/setgid dropped
  # Ports below this limit need root. Docker sets it to 0 in a container's own
  # network namespace; with host networking it is usually 1024.
  limit="$(cat /proc/sys/net/ipv4/ip_unprivileged_port_start 2>/dev/null)"
  for port in "$RTTYS_WEBUI_PORT" "$RTTYS_HTTP_PROXY_PORT" \
              "$RTTYS_DEVICE_PORT" "$RTTYS_DEVICE_MTLS_PORT"; do
    [ "$port" -ge "$limit" ] 2>/dev/null || return 1
  done
}

# hand_over gives $RUN_AS what rttys reads and writes: the database directory,
# which releases running as root left owned by root, the rendered config, and a
# private copy of the operator's web certificate, whose key on the read-only
# mount is usually readable by root only.
hand_over() {
  # Only entries not owned yet, so a restart does not touch every file.
  find /home/database \( ! -user 65532 -o ! -group 65532 \) -exec chown -h "$RUN_AS" {} + 2>/dev/null
  [ -z "$(find /home/database \( ! -user 65532 -o ! -group 65532 \) | head -n 1)" ] || return 1
  chown "$RUN_AS" /home/rttys.conf || return 1

  # Copied on every start, as the operator may have replaced or removed it.
  rm -rf "$WEB_CERT_COPY" || return 1
  for f in glkvm.cer glkvm.key glkvm_cer glkvm_key; do
    [ -f "/home/certificate/$f" ] || continue
    mkdir -p "$WEB_CERT_COPY" && cp "/home/certificate/$f" "$WEB_CERT_COPY/$f" || return 1
  done
  if [ -d "$WEB_CERT_COPY" ]; then
    chown -R "$RUN_AS" "$WEB_CERT_COPY" && chmod -R go-rwx "$WEB_CERT_COPY" || return 1
    export GLKVM_WEB_CERT_DIR="$WEB_CERT_COPY"
  fi
}

# -------- Dispatch by first arg --------
case "$1" in
  rttys)
    # A fresh volume has no schema, and the app refuses to start without one.
    # The image carries a copy so `mkdir database` is enough to begin.
    if [ ! -f /home/database/schema.sql ] && [ -f /opt/rttys/schema.sql ]; then
      mkdir -p /home/database
      cp /opt/rttys/schema.sql /home/database/schema.sql
      echo "seeded /home/database/schema.sql from the image"
    fi

    # Exported: render reads the environment, so plain shell variables would
    # leave these empty when nothing else (such as compose) sets them.
    export RTTYS_DEVICE_PORT="${RTTYS_DEVICE_PORT:-5912}"
    export RTTYS_DEVICE_MTLS_PORT="${RTTYS_DEVICE_MTLS_PORT:-5915}"
    export RTTYS_LEGACY_TOKEN_ACCESS="${RTTYS_LEGACY_TOKEN_ACCESS:-true}"
    export RTTYS_WEBUI_PORT="${RTTYS_WEBUI_PORT:-443}"
    export RTTYS_HTTP_PROXY_PORT="${RTTYS_HTTP_PROXY_PORT:-10443}"
    export TURN_PORT="${TURN_PORT:-3478}"

    render /tpl/rttys.conf.tmpl /home/rttys.conf \
      RTTYS_TOKEN RTTYS_PASS RTTYS_ADMIN_NAME \
      GLKVM_ACCESS_IP TURN_PORT TURN_USER TURN_PASS \
      RTTYS_DEVICE_PORT RTTYS_DEVICE_MTLS_PORT RTTYS_LEGACY_TOKEN_ACCESS \
      RTTYS_WEBUI_PORT RTTYS_HTTP_PROXY_PORT \
      LDAP_ENABLED LDAP_SERVER LDAP_PORT LDAP_USE_TLS \
      LDAP_BIND_DN LDAP_BIND_PASSWORD LDAP_BASE_DN \
      LDAP_USER_FILTER LDAP_ALLOWED_GROUPS LDAP_ALLOWED_USERS \
      LDAP_ADMIN_GROUP LDAP_ADMIN_USERS \
      OIDC_ENABLED OIDC_PRIMARY_LOGIN OIDC_CLIENT_ID OIDC_AUTH_URL OIDC_TOKEN_URL \
      OIDC_REDIRECT_URL OIDC_CLIENT_SECRET OIDC_SCOPES OIDC_ALLOWED_USERS OIDC_ISSUER \
      OIDC_ALLOWED_SUBS OIDC_ALLOWED_USERNAMES OIDC_ALLOWED_GROUPS \
      OIDC_ADMIN_GROUP OIDC_ADMIN_USERS
    chmod 0600 /home/rttys.conf   # it holds the passwords

    if [ "$(id -u)" = 0 ]; then
      if can_drop_privileges && hand_over; then
        exec su-exec "$RUN_AS" rttys -c /home/rttys.conf
      fi
      echo "warning: rttys cannot run as $RUN_AS here, so it runs as root" >&2
    fi
    exec rttys -c /home/rttys.conf
    ;;

  coturn)
    export TURN_PORT="${TURN_PORT:-3478}"
    # No built-in account: a known one would let anyone relay through it.
    if [ -z "${TURN_USER:-}" ] || [ -z "${TURN_PASS:-}" ]; then
      echo "TURN_USER and TURN_PASS are not set: set them in .env (the same values for rttys and coturn)" >&2
      exit 1
    fi

    mkdir -p /tmp
    render /tpl/turnserver.conf.tmpl /tmp/turnserver.conf \
      GLKVM_ACCESS_IP TURN_PORT TURN_USER TURN_PASS

    exec turnserver -c /tmp/turnserver.conf
    ;;

  *)
    exec "$@"
    ;;
esac
