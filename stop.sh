#!/bin/bash
# Para o media-server nativo + tunnel.
cd "$(dirname "$0")"

for name in server tunnel; do
  if [ -f "$name.pid" ]; then
    PID=$(cat "$name.pid")
    if kill -0 "$PID" 2>/dev/null; then
      kill "$PID" && echo "$name parado (PID $PID)"
    fi
    rm -f "$name.pid"
  fi
done

# garante que nada ficou solto
pkill -f "./media-server" 2>/dev/null || true
pkill -f "cloudflared tunnel --no-autoupdate --url http://localhost" 2>/dev/null || true
echo "ok."
