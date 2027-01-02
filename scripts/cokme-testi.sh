#!/usr/bin/env bash
# ★ BU SCRIPT SİZİN YAZACAĞINIZ KISIMDIR.
#
# Ödev dokümanındaki T2 ve T3 senaryolarını otomatik çalıştırmalı ve her biri
# için sonucu GECTI ya da KALDI olarak basmalıdır. Örnek çıktı:
#
#   T2 (1 düğüm kill -9, 10.000 GET + 20 ASK):  GECTI
#   T3 (yük altında kill -9 ve yeniden başlatma): KALDI  (OK almış 3 id okunamadı: 4411 4412 4415)
#
# İpuçları:
#   - Kümeyi sahte-embedder ile başlatınız (EMBEDDER=sahte-embedder).
#   - Düğüm öldürmek:   docker kill -s KILL vektor-deposu-dugum-3
#     başlatmak:        docker start vektor-deposu-dugum-3
#   - Komut göndermek:  scripts/yukle.sh, scripts/sor.sh ya da doğrudan nc
#   - OK almış id'lerin listesini bir dosyada tutunuz; sonra hepsini GET ile doğrulayınız.
#!/usr/bin/env bash
set -euo pipefail

KOORD_HOST="${KOORD_HOST:-127.0.0.1}"
KOORD_PORT="${KOORD_PORT:-7000}"
DUGUM_ADI="${DUGUM_ADI:-vektor-deposu-dugum-3}"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

komut_gonder() {
  printf '%s\n' "$1" | nc -w 5 "$KOORD_HOST" "$KOORD_PORT"
}

OK_T2="$TMP_DIR/t2_ok.txt"
: > "$OK_T2"

for i in $(seq 1 200); do
  id="t2-$i"
  yanit="$(komut_gonder "ADD $id Test cumlesi $i")"
  if [[ "$yanit" == OK* ]]; then
    echo "$id" >> "$OK_T2"
  fi
done

docker kill -s KILL "$DUGUM_ADI" >/dev/null 2>&1 || true

eksik_get=0
while read -r id; do
  yanit="$(komut_gonder "GET $id")"
  if [[ "$yanit" == ERR* || -z "$yanit" ]]; then
    eksik_get=$((eksik_get + 1))
  fi
done < "$OK_T2"

ask_ok=0
for q in $(seq 1 20); do
  yanit="$(komut_gonder "ASK 3 soru $q")"
  if [[ -n "$yanit" && "$yanit" != ERR* ]]; then
    ask_ok=$((ask_ok + 1))
  fi
done

docker start "$DUGUM_ADI" >/dev/null 2>&1 || true
sleep 2

if [[ "$eksik_get" -eq 0 && "$ask_ok" -eq 20 ]]; then
  echo "T2 (1 dugum kill -9, GET + 20 ASK):  GECTI"
else
  echo "T2 (1 dugum kill -9, GET + 20 ASK):  KALDI  (eksik GET: $eksik_get, basarili ASK: $ask_ok/20)"
fi

OK_T3="$TMP_DIR/t3_ok.txt"
: > "$OK_T3"

(
  for i in $(seq 2001 2300); do
    id="t3-$i"
    yanit="$(komut_gonder "ADD $id Yuk cumlesi $i")"
    if [[ "$yanit" == OK* ]]; then
      echo "$id" >> "$OK_T3"
    fi
  done
) &
YUK_PID=$!

sleep 0.5
docker kill -s KILL "$DUGUM_ADI" >/dev/null 2>&1 || true
wait "$YUK_PID" || true

docker start "$DUGUM_ADI" >/dev/null 2>&1 || true
sleep 3

kayip_idler=()
while read -r id; do
  yanit="$(komut_gonder "GET $id")"
  if [[ "$yanit" == ERR* || -z "$yanit" ]]; then
    kayip_idler+=("$id")
  fi
done < "$OK_T3"

if [[ "${#kayip_idler[@]}" -eq 0 ]]; then
  echo "T3 (yuk altinda kill -9 ve yeniden baslatma): GECTI"
else
  echo "T3 (yuk altinda kill -9 ve yeniden baslatma): KALDI  (OK almis ${#kayip_idler[@]} id okunamadi: ${kayip_idler[*]})"
fi 