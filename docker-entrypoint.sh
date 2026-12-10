#!/bin/sh
set -eu

data_dir=/app/data
secrets_file="${data_dir}/.meridian-secrets"
meridian_user=meridian
meridian_group=meridian
meridian_binary=/app/meridian

fail() {
    printf 'meridian-entrypoint: %s\n' "$*" >&2
    exit 1
}

is_meridian_command=0
if [ "$#" -eq 0 ]; then
    set -- "$meridian_binary"
    is_meridian_command=1
else
    case "$1" in
        ./meridian|meridian|/app/meridian)
            shift
            set -- "$meridian_binary" "$@"
            is_meridian_command=1
            ;;
        -*|admin)
            set -- "$meridian_binary" "$@"
            is_meridian_command=1
            ;;
    esac
fi

# Explicit shell/debug commands keep normal Docker ENTRYPOINT semantics and do
# not create or change application data merely by opening a shell.
if [ "$is_meridian_command" -ne 1 ]; then
    exec "$@"
fi

generate_secret() {
    secret=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
    [ "${#secret}" -eq 64 ] || fail "failed to generate a secure random secret"
    printf '%s' "$secret"
}

validate_secret() {
    name=$1
    value=$2
    [ "${#value}" -ge 32 ] || fail "$name must be at least 32 bytes"
    case "$value" in
        *[[:space:]]*) fail "$name must not contain whitespace" ;;
    esac
}

saved_jwt=
saved_upstream=
saved_dynamic=
saved_setup=
saved_credential=
if [ -e "$secrets_file" ]; then
    if [ ! -f "$secrets_file" ] || [ -L "$secrets_file" ]; then
        fail "$secrets_file must be a regular file"
    fi
    while IFS='=' read -r name value || [ -n "$name$value" ]; do
        case "$name" in
            ''|'#'*) ;;
            JWT_SECRET) saved_jwt=$value ;;
            UPSTREAM_HEADER_KEY) saved_upstream=$value ;;
            DYNAMIC_ROUTE_KEY) saved_dynamic=$value ;;
            SETUP_TOKEN) saved_setup=$value ;;
            MERIDIAN_SECRET_KEY) saved_credential=$value ;;
            *) fail "unexpected entry in $secrets_file: $name" ;;
        esac
    done < "$secrets_file"
fi

setup_generated=0
if [ -n "${JWT_SECRET:-}" ]; then jwt=$JWT_SECRET
elif [ -n "$saved_jwt" ]; then jwt=$saved_jwt
else jwt=$(generate_secret)
fi

if [ -n "${UPSTREAM_HEADER_KEY:-}" ]; then upstream=$UPSTREAM_HEADER_KEY
elif [ -n "$saved_upstream" ]; then upstream=$saved_upstream
else upstream=$(generate_secret)
fi

if [ -n "${DYNAMIC_ROUTE_KEY:-}" ]; then dynamic=$DYNAMIC_ROUTE_KEY
elif [ -n "$saved_dynamic" ]; then dynamic=$saved_dynamic
else dynamic=$(generate_secret)
fi

if [ -n "${SETUP_TOKEN:-}" ]; then setup=$SETUP_TOKEN
elif [ -n "$saved_setup" ]; then setup=$saved_setup
else
    setup=$(generate_secret)
    setup_generated=1
fi

if [ -n "${MERIDIAN_SECRET_KEY:-}" ]; then credential=$MERIDIAN_SECRET_KEY
elif [ -n "$saved_credential" ]; then credential=$saved_credential
else credential=$(generate_secret)
fi

validate_secret UPSTREAM_HEADER_KEY "$upstream"
validate_secret JWT_SECRET "$jwt"
validate_secret DYNAMIC_ROUTE_KEY "$dynamic"
validate_secret MERIDIAN_SECRET_KEY "$credential"
validate_secret SETUP_TOKEN "$setup"

[ "$jwt" != "$upstream" ] || fail "UPSTREAM_HEADER_KEY must differ from JWT_SECRET"
[ "$dynamic" != "$jwt" ] || fail "DYNAMIC_ROUTE_KEY must differ from JWT_SECRET"
[ "$dynamic" != "$upstream" ] || fail "DYNAMIC_ROUTE_KEY must differ from UPSTREAM_HEADER_KEY"
[ "$setup" != "$jwt" ] || fail "SETUP_TOKEN must differ from JWT_SECRET"
[ "$setup" != "$upstream" ] || fail "SETUP_TOKEN must differ from UPSTREAM_HEADER_KEY"
[ "$setup" != "$dynamic" ] || fail "SETUP_TOKEN must differ from DYNAMIC_ROUTE_KEY"
[ "$credential" != "$jwt" ] || fail "MERIDIAN_SECRET_KEY must differ from JWT_SECRET"
[ "$credential" != "$upstream" ] || fail "MERIDIAN_SECRET_KEY must differ from UPSTREAM_HEADER_KEY"
[ "$credential" != "$dynamic" ] || fail "MERIDIAN_SECRET_KEY must differ from DYNAMIC_ROUTE_KEY"

umask 077
mkdir -p "$data_dir"
tmp_file=$(mktemp "${secrets_file}.tmp.XXXXXX") \
    || fail "failed to create a temporary secrets file"
trap 'rm -f -- "$tmp_file"' EXIT HUP INT TERM
{
    printf '# Generated and managed by the Meridian Docker entrypoint.\n'
    printf 'JWT_SECRET=%s\n' "$jwt"
    printf 'UPSTREAM_HEADER_KEY=%s\n' "$upstream"
    printf 'DYNAMIC_ROUTE_KEY=%s\n' "$dynamic"
    printf 'MERIDIAN_SECRET_KEY=%s\n' "$credential"
    printf 'SETUP_TOKEN=%s\n' "$setup"
} > "$tmp_file"
chmod 0600 "$tmp_file"
mv -f "$tmp_file" "$secrets_file"
trap - EXIT HUP INT TERM

export "JWT_SECRET=$jwt"
export "UPSTREAM_HEADER_KEY=$upstream"
export "DYNAMIC_ROUTE_KEY=$dynamic"
export "MERIDIAN_SECRET_KEY=$credential"
export "SETUP_TOKEN=$setup"

if [ "$(id -u)" -eq 0 ]; then
    # Only the fixed application data directory is normalized. This makes a
    # fresh bind mount writable without broadening the ownership scope.
    chown -R "$meridian_user:$meridian_group" "$data_dir"
    chmod 0700 "$data_dir"
    chmod 0600 "$secrets_file"
fi

is_stable_version() {
    case "$1" in
        v[0-9]*.[0-9]*.[0-9]*)
            printf '%s\n' "$1" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
            ;;
        *)
            return 1
            ;;
    esac
}

version_gt() {
    is_stable_version "$1" || return 1
    is_stable_version "$2" || return 1
    awk -v a="${1#v}" -v b="${2#v}" 'BEGIN {
        split(a, av, ".");
        split(b, bv, ".");
        for (i = 1; i <= 3; i++) {
            if (av[i] + 0 > bv[i] + 0) exit 0;
            if (av[i] + 0 < bv[i] + 0) exit 1;
        }
        exit 1;
    }'
}

read_regular_line() {
    if [ -f "$1" ] && [ ! -L "$1" ]; then
        tr -d '\r\n' < "$1"
    fi
}

is_main_daemon=1
if [ "$#" -gt 1 ]; then
    case "$2" in
        --version|-v|--healthcheck|admin|tls|agent|update-agent)
            is_main_daemon=0
            ;;
    esac
fi

image_version=$("$meridian_binary" --version 2>/dev/null | tr -d '\r\n' || true)
selected_binary=$meridian_binary
updater_dir="${data_dir}/.updater"
current_file="${updater_dir}/current"
previous_file="${updater_dir}/previous"
pending_file="${updater_dir}/pending"
attempts_file="${updater_dir}/boot_attempts"
state_file="${updater_dir}/state.json"

if [ -d "$updater_dir" ] && [ ! -L "$updater_dir" ]; then
    overlay_version=$(read_regular_line "$current_file")
    if [ -n "$overlay_version" ]; then
        if version_gt "$overlay_version" "$image_version"; then
            pending_version=$(read_regular_line "$pending_file")
            if [ "$is_main_daemon" -eq 1 ] && [ "$pending_version" = "$overlay_version" ]; then
                boot_attempts=$(read_regular_line "$attempts_file")
                case "$boot_attempts" in
                    ''|*[!0-9]*) boot_attempts=0 ;;
                esac
                if [ "$boot_attempts" -ge 2 ]; then
                    printf 'meridian-entrypoint: overlay %s failed to become healthy after %s attempts; rolling back\n' "$overlay_version" "$boot_attempts" >&2
                    prev_version=$(read_regular_line "$previous_file")
                    if [ -n "$prev_version" ] && version_gt "$prev_version" "$image_version" && [ -f "${updater_dir}/meridian-${prev_version}" ] && [ ! -L "${updater_dir}/meridian-${prev_version}" ]; then
                        printf '%s\n' "$prev_version" > "$current_file"
                        overlay_version=$prev_version
                    else
                        rm -f -- "$current_file"
                        overlay_version=
                    fi
                    rm -f -- "$pending_file" "$attempts_file"
                    printf '{"state":"failed","version":"%s","message":"新版本启动失败，已自动回滚到原版本"}\n' "$pending_version" > "$state_file"
                else
                    printf '%s\n' "$((boot_attempts + 1))" > "$attempts_file"
                fi
            fi

            if [ -n "$overlay_version" ]; then
                overlay_bin="${updater_dir}/meridian-${overlay_version}"
                if [ -f "$overlay_bin" ] && [ ! -L "$overlay_bin" ]; then
                    if [ "$(id -u)" -eq 0 ]; then
                        chown "$meridian_user:$meridian_group" "$overlay_bin"
                        chmod 0700 "$overlay_bin"
                        if command -v setcap >/dev/null 2>&1; then
                            setcap cap_net_bind_service=+ep "$overlay_bin" 2>/dev/null || true
                        fi
                    fi
                    if [ -x "$overlay_bin" ]; then
                        selected_binary=$overlay_bin
                    fi
                fi
            fi
        else
            # The container image is equal to or newer than the persisted overlay;
            # prefer the built-in image binary and clear obsolete overlay markers.
            rm -f -- "$current_file" "$pending_file" "$attempts_file"
        fi
    fi
    if [ "$(id -u)" -eq 0 ]; then
        chown "$meridian_user:$meridian_group" "$updater_dir"
        for meta_file in "$current_file" "$previous_file" "$pending_file" "$attempts_file" "$state_file"; do
            if [ -f "$meta_file" ] && [ ! -L "$meta_file" ]; then
                chown "$meridian_user:$meridian_group" "$meta_file"
                chmod 0600 "$meta_file"
            fi
        done
    fi
fi

export MERIDIAN_DOCKER_SELF_UPDATE=1
export "MERIDIAN_DOCKER_DATA_DIR=$data_dir"
export "MERIDIAN_DOCKER_IMAGE_VERSION=$image_version"

shift
set -- "$selected_binary" "$@"

if [ "$setup_generated" -eq 1 ]; then
    printf '\nMeridian 首次初始化令牌: %s\n' "$setup"
    printf '请打开面板创建管理员；以后可用 docker compose logs meridian 查找此令牌。\n\n'
fi

if [ "$(id -u)" -eq 0 ]; then
    exec su-exec "$meridian_user:$meridian_group" "$@"
fi
exec "$@"
