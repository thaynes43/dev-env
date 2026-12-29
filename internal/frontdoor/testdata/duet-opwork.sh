#!/bin/sh
set -eu
dir=${0%/*}
if [ "${KUBECONFIG+x}${KUBERNETES_SERVICE_HOST+x}${GH_TOKEN+x}" != "" ] ||
   [ "$OPWORK_SESSION:$OPWORK_AGENT:$OPWORK_WRITE_ORIGIN" != "claude-duet:claude-duet:claude-duet" ] ||
   [ "$1" != "--project=haynes-engineering" ] ||
   [ "$(cat "$OPWORK_TOKEN_FILE")" != "fixture-tracker-credential" ]; then
    echo "unexpected opwork environment" >&2
    exit 1
fi
shift
printf '%s\n' "$*" >> "$dir/opwork.calls"
case "$1:${2-}" in
    show:* )
        if [ "$3" = --comments ]; then
            printf '%s\n' 'comment result-marker opapi-aaaaaaaaaaaaaaaaaaaa ghp_bbbbbbbbbbbbbbbbbbbb github_pat_cccccccccccccccccccc sk-ant-dddddddddddddddddddd sk-proj-eeeeeeeeeeeeeeeeeeee eyJ0eXAiOiJKV1QifQ.eyJmb28iOiJiYXIifQ.signature Bearer fixture-header-secret Meatball'
            printf '%s\n' '-----BEGIN PRIVATE KEY-----' 'fixture-key-contents' '-----END PRIVATE KEY-----'
            exit 0
        fi
        test "$3" = --edit-state
        owner=''
        status='In progress'
        held=false
        closed=false
        case "$2" in
            2) status='On hold'; held=true ;;
            3) owner='agent | worktree other-coord | branch agent/other-coord' ;;
            4) owner='claude-duet' ;;
            5) owner='agent | worktree duet-coord | branch agent/duet-coord' ;;
            6) status='Accepted'; closed=true ;;
            8) exit 3 ;;
        esac
        printf '{"id":%s,"lockVersion":9,"owner":"%s","status":"%s","priority":"Normal","hold":%s,"closed":%s}\n' \
            "$2" "$owner" "$status" "$held" "$closed"
        ;;
    groom:*|order:*|status:* )
        for arg in "$@"; do
            if [ "$arg" = --expect-lock=9 ]; then
                if [ "$2" = 7 ]; then
                    echo 'conflict: item changed' >&2
                    exit 3
                fi
                echo 'mutation applied'
                exit 0
            fi
        done
        echo 'missing original item lock' >&2
        exit 2
        ;;
    comment:* )
        test "$3" = -
        cat >> "$dir/opwork.comments"
        printf '\n' >> "$dir/opwork.comments"
        if [ "$2" = 9 ]; then
            echo 'comment not confirmed' >&2
            exit 5
        fi
        echo 'comment recorded'
        ;;
    create:* )
        case "$*" in *--source-key=claude-duet-*) echo 'story created';; *) exit 2;; esac
        ;;
    search:* ) echo 'search result-marker';;
esac
