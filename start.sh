#!/bin/bash
# Roda o media-server NATIVO no WSL (sem Docker) + tunnel Cloudflare.
# Toda a config vem do .env (copie de .env.example). Logs e PIDs ficam aqui.
set -e
cd "$(dirname "$0")"

# ── carrega .env ────────────────────────────────────────
if [ -f .env ]; then
  set -a; . ./.env; set +a
fi

# ── config (com defaults) ───────────────────────────────
export MEDIA_DIR="${MEDIA_PATH:-./media}"
export THUMB_DIR="${THUMB_PATH:-./thumbs}"
export APP_PASSWORD="${APP_PASSWORD:-}"
export PORT="${PORT:-8080}"
# WSL2 tem RAM limitada e swapa pro SSD sob pressão. Mantemos o app PEQUENO:
# GC agressivo e poucos decodes simultâneos evitam estourar a swap.
export GOMEMLIMIT="${GOMEMLIMIT:-1200MiB}"
export GOGC="${GOGC:-50}"
# poucos workers = menor pico de RAM (cada imagem grande ~200MB ao decodificar)
export GEN_WORKERS="${GEN_WORKERS:-2}"
# rescan periódico (min). 0 = só ao subir
export RESCAN_MINUTES="${RESCAN_MINUTES:-30}"

mkdir -p "$THUMB_DIR"

# ── (WSL) monta o drive se MEDIA_DIR for um /mnt/<x> ausente ─────────
if [ ! -d "$MEDIA_DIR" ]; then
  case "$MEDIA_DIR" in
    /mnt/?|/mnt/?/*)
      drive=$(printf '%s' "$MEDIA_DIR" | sed -E 's#^/mnt/([a-zA-Z]).*#\1#')
      up=$(printf '%s' "$drive" | tr '[:lower:]' '[:upper:]')
      echo "$MEDIA_DIR não existe. Tentando montar ${up}: …"
      sudo mkdir -p "/mnt/$drive"
      sudo mount -t drvfs "${up}:" "/mnt/$drive" || true
      ;;
  esac
fi
if [ ! -d "$MEDIA_DIR" ]; then
  echo "MEDIA_DIR não encontrado: $MEDIA_DIR  (ajuste MEDIA_PATH no .env)"
  exit 1
fi

# ── não rodar duplicado ─────────────────────────────────
if [ -f server.pid ] && kill -0 "$(cat server.pid)" 2>/dev/null; then
  echo "Já está rodando (PID $(cat server.pid)). Use ./stop.sh primeiro."
  exit 1
fi

# ── compila (rápido; pega mudanças) ─────────────────────
echo "Compilando…"
go build -ldflags="-s -w" -o media-server .

# ── sobe o servidor ─────────────────────────────────────
echo "Subindo servidor…"
nohup ./media-server > server.log 2>&1 &
echo $! > server.pid

# ── sobe o tunnel ───────────────────────────────────────
echo "Subindo tunnel…"
nohup cloudflared tunnel --no-autoupdate --url "http://localhost:$PORT" > tunnel.log 2>&1 &
echo $! > tunnel.pid

# ── espera e mostra a URL ───────────────────────────────
echo -n "Aguardando URL do tunnel"
URL=""
for i in $(seq 1 30); do
  URL=$(grep -o "https://[a-z0-9-]*\.trycloudflare\.com" tunnel.log 2>/dev/null | tail -1)
  [ -n "$URL" ] && break
  echo -n "."
  sleep 1
done
echo ""

if [ -n "$URL" ]; then
  echo ""
  echo "════════════════════════════════════════════════"
  echo "  🔗  $URL"
  [ -n "$APP_PASSWORD" ] && echo "  🔑  senha: $APP_PASSWORD"
  echo "════════════════════════════════════════════════"
  echo ""
  echo "Logs:   tail -f server.log  |  tail -f tunnel.log"
  echo "Parar:  ./stop.sh"
else
  echo "Tunnel demorou. Veja tunnel.log"
fi
