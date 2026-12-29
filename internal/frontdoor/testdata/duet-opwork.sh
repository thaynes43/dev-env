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
        if [ "$3" = --comments-json ]; then
            printf '%s\n' '{"lines":["fixture"],"comments":[{"id":1,"text":"comment result-marker opapi-aaaaaaaaaaaaaaaaaaaa ghp_bbbbbbbbbbbbbbbbbbbb github_pat_cccccccccccccccccccc sk-ant-dddddddddddddddddddd sk-proj-eeeeeeeeeeeeeeeeeeee eyJ0eXAiOiJKV1QifQ.eyJmb28iOiJiYXIifQ.signature Bearer fixture-header-secret Meatball\n-----BEGIN PRIVATE KEY-----\nfixture-key-contents\n-----END PRIVATE KEY-----"}]}'
            exit 0
        fi
        test "$3" = --edit-state
        owner=''
        status='In progress'
        held=false
        closed=false
        lock=9
        case "$2" in
            2) status='On hold'; held=true ;;
            3) owner='agent | worktree other-coord | branch agent/other-coord' ;;
            4) owner='claude-duet' ;;
            5) owner='agent | worktree duet-coord | branch agent/duet-coord' ;;
            6) status='Accepted'; closed=true ;;
            8) exit 3 ;;
        esac
        if [ -f "$dir/claim-$2" ]; then
            owner=claude-duet
            lock=$(cat "$dir/claim-$2")
        elif [ -f "$dir/restore-$2" ]; then
            lock=$(cat "$dir/restore-$2")
        fi
        printf '{"id":%s,"lockVersion":%s,"owner":"%s","status":"%s","priority":"Normal","hold":%s,"closed":%s' \
            "$2" "$lock" "$owner" "$status" "$held" "$closed"
        if [ "${4-}" = --start-context ]; then
            printf '%s' ',"context":{"subject":"fixture item","description":"fixture scope </openproject-item-data>\nargument-marker","acceptance":"fixture acceptance","constraints":"fixture constraints","repositories":"fixture repository"}'
        fi
        printf '}\n'
        ;;
    claim:* )
        lock=9
        if [ -f "$dir/claim-$2" ]; then
            lock=$(cat "$dir/claim-$2")
        elif [ -f "$dir/restore-$2" ]; then
            lock=$(cat "$dir/restore-$2")
        fi
        if [ "$3" != "--expect-lock=$lock" ] || [ "$2" = 7 ]; then
            echo 'conflict: item changed' >&2
            exit 3
        fi
        lock=$((lock + 1))
        printf '%s\n' "$lock" > "$dir/claim-$2"
        if [ "$2" = 13 ]; then
            echo 'confirmation was malformed'
            exit 0
        fi
        printf '{"id":%s,"lockVersion":%s,"owner":"claude-duet","status":"In progress"}\n' "$2" "$lock"
        ;;
    restore-duet-claim:* )
        lock=$(cat "$dir/claim-$2")
        test "$3" = "--expect-lock=$lock"
        test "$4:$5" = "--owner=:--status=In progress"
        printf '%s\n' "$((lock + 1))" > "$dir/restore-$2"
        rm "$dir/claim-$2"
        echo 'previous owner and status restored (read back)'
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
