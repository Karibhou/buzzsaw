#!/bin/sh
# Forgejo tuning testbed helper. Usage:
#   forgejo-tune.sh up NS "SEEDS" [VAR=value ...]   render, apply, create user and token, copy binaries
#   forgejo-tune.sh start NS "SEEDS"                start queueload in each runner pod (nohup)
#   forgejo-tune.sh fetch NS "SEEDS" OUTDIR         copy result JSON files back
#   forgejo-tune.sh down NS                         delete the namespace (and its PVCs)
# Variables for up: FJIMAGE, PGARGS, FJENV, PGVOL, DATAVOL, CTX.
set -eu
CTX="${CTX:-hive-ci}"
FJIMAGE="${FJIMAGE:-codeberg.org/forgejo/forgejo:15@sha256:bdd1a2a2f684d323e865dfcfa0344ce2c84a9b2a0565b7721d18b1ca79080749}"
PGARGS="${PGARGS:-}"
FJENV="${FJENV:-}"
if [ -z "$PGARGS" ]; then PGARGS='"-c", "log_min_messages=warning"'; fi
if [ -z "$FJENV" ]; then FJENV='{name: FORGEJO__log__MODE, value: console}'; fi
RATE="${RATE:-1712}"
GEN="${GEN:-25m}"
DRAIN="${DRAIN:-25m}"
CIWALL="${CIWALL:-12m}"
BIN="${BIN:-./bin-linux}"
K="kubectl --context $CTX"

cmd="$1"; ns="$2"
case "$cmd" in
up)
  seeds="$3"
  $K create namespace "$ns" >/dev/null 2>&1 || true
  for s in $seeds; do
    pgvol="persistentVolumeClaim: {claimName: pg-s$s}"
    datavol="persistentVolumeClaim: {claimName: fj-s$s}"
    if [ -n "${PGVOL:-}" ]; then pgvol="$PGVOL"; fi
    if [ -n "${DATAVOL:-}" ]; then datavol="$DATAVOL"; fi
    sed -e "s#__NS__#$ns#g" -e "s#__SEED__#s$s#g" -e "s#__FJIMAGE__#$FJIMAGE#g" \
        -e "s#__PGARGS__#$PGARGS#g" -e "s#__FJENV__#$FJENV#g" \
        -e "s#__PGVOL__#$pgvol#g" -e "s#__DATAVOL__#$datavol#g" \
        test/load/forgejo-tune.yaml | $K apply -f -
  done
  for s in $seeds; do
    $K -n "$ns" rollout status "deploy/postgres-s$s" --timeout=300s
    $K -n "$ns" rollout status "deploy/forgejo-s$s" --timeout=300s
    $K -n "$ns" wait --for=condition=Ready "pod/runner-s$s" --timeout=300s
    $K -n "$ns" exec "deploy/postgres-s$s" -- psql -U forgejo -d forgejo -c "CREATE EXTENSION IF NOT EXISTS pg_stat_statements" >/dev/null
    sleep 5
    $K -n "$ns" exec "deploy/forgejo-s$s" -- su git -c "forgejo admin user create --admin --username buzzci --password loadtest-pass1 --email buzzci@example.com --must-change-password=false" >/dev/null
    tok=$($K -n "$ns" exec "deploy/forgejo-s$s" -- su git -c "forgejo admin user generate-access-token --username buzzci --scopes all --raw")
    $K -n "$ns" exec "pod/runner-s$s" -- sh -c "echo '$tok' > /root/token && chmod 600 /root/token"
    $K -n "$ns" exec "pod/runner-s$s" -- apk add --no-cache git ca-certificates >/dev/null
    $K -n "$ns" cp "$BIN/${BUZZBIN:-buzzsaw}" "runner-s$s:/root/buzzsaw"
    $K -n "$ns" cp "$BIN/queueload" "runner-s$s:/root/queueload"
    $K -n "$ns" exec "pod/runner-s$s" -- chmod +x /root/buzzsaw /root/queueload
  done
  ;;
start)
  seeds="$3"
  for s in $seeds; do
    $K -n "$ns" exec "pod/runner-s$s" -- sh -c "cd /root && FORGEJO_TOKEN=\$(cat token) nohup ./queueload -api http://forgejo-s$s:3000/api/v1 -buzzsaw ./buzzsaw -rate $RATE -gen $GEN -drain $DRAIN -ci-wall $CIWALL -bad 0.03 -lanes 20 -batch 6 -depth 5 ${REALCI:+-real-ci} -seed $s -queue-args '-isolate-failures -bisect-fanout 3 -max-bisect-builds 5 ${QEXTRA:-}' -out result-$s.json > run-$s.log 2>&1 &"
  done
  ;;
fetch)
  seeds="$3"; out="$4"
  mkdir -p "$out"
  for s in $seeds; do
    $K -n "$ns" cp "runner-s$s:/root/result-$s.json" "$out/$ns-s$s.json" || true
  done
  ;;
swap)
  seeds="$3"; bin="$4"
  for s in $seeds; do
    pod=$($K -n "$ns" get pod -l app=forgejo-s$s -o name | cut -d/ -f2)
    $K -n "$ns" cp "$bin" "$pod:/data/gitea-swap.gz"
    $K -n "$ns" cp "${ASSETS:-../assets.tgz}" "$pod:/data/assets.tgz"
    $K -n "$ns" exec "$pod" -- sh -c "gunzip -c /data/gitea-swap.gz > /app/gitea/gitea.new && chmod +x /app/gitea/gitea.new && mv /app/gitea/gitea.new /app/gitea/gitea && tar xzf /data/assets.tgz -C /data/gitea && chown -R git:git /data/gitea/options /data/gitea/templates /data/gitea/public && rm /data/gitea-swap.gz /data/gitea-swap && kill \$(pidof gitea) || true"
  done
  ;;
down)
  $K delete namespace "$ns" --wait=false
  ;;
esac
