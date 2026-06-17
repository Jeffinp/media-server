#!/bin/bash
# Mostra a URL atual do Cloudflare Tunnel (muda a cada restart do quick tunnel)
URL=$(docker logs media-server-tunnel-1 2>&1 | grep -o "https://[a-z-]*\.trycloudflare\.com" | tail -1)
if [ -z "$URL" ]; then
  echo "Tunnel não está rodando. Suba com: docker compose up -d"
else
  echo "$URL"
fi
