<div align="center">

# 📸 Media Server

**Galeria de fotos e vídeos auto-hospedada — um único binário Go, sem banco de dados, acessível de qualquer lugar via Cloudflare Tunnel.**

[![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![PWA](https://img.shields.io/badge/PWA-instalável-5A0FC8?logo=pwa&logoColor=white)](#-pwa--offline)
[![Docker](https://img.shields.io/badge/Docker-compose-2496ED?logo=docker&logoColor=white)](#-rodando-com-docker-recomendado)
[![Sem banco](https://img.shields.io/badge/Banco_de_dados-nenhum-success)](#-arquitetura)
[![Licença](https://img.shields.io/badge/Licença-MIT-green)](#-licença)

**🇧🇷 Português** · [🇺🇸 English](./README.en.md)

</div>

---

## 🎯 O que é

Servidor de mídia pessoal pensado para rodar em casa (PC/WSL) e expor **com segurança** uma biblioteca de milhares de fotos e vídeos pela internet — sem abrir portas no roteador, sem nuvem de terceiros, sem banco de dados.

O foco do projeto foi **performance em hardware limitado**: a biblioteca de teste tem ~20.000 arquivos num HD externo lento (WSL2 + drvfs), com apenas ~7 GB de RAM disponíveis. Cada decisão de engenharia partiu dessa restrição.

> **Por que isso importa num portfólio?** O desafio interessante aqui não é "listar arquivos" — é fazer isso ficar **instantâneo e estável** quando o disco é lento, a RAM é pouca e o cliente pode ser um iPhone numa rede móvel. As seções [Otimizações](#-otimizações--técnicas) e [Problemas que enfrentei](#-problemas-reais-que-enfrentei-e-como-resolvi) contam essa história.

---

## ✨ Funcionalidades

|                               |                                                                                                                                    |
| ----------------------------- | ---------------------------------------------------------------------------------------------------------------------------------- |
| 🖼️ **Galeria unificada**      | Imagens (`jpg/png/gif/webp/bmp`) e vídeos (`mp4/mov/mkv/webm/avi/m4v/3gp`) na mesma timeline, ordenados por data de captura (EXIF) |
| ⚡ **Thumbnails sob demanda** | Geração lazy de miniaturas 400px, cacheadas para sempre. LQIP _blur-up_ para carregamento percebido instantâneo                    |
| 🎬 **Thumbnails de vídeo**    | Frame representativo extraído via `ffmpeg`, com timeout para vídeos corrompidos                                                    |
| 📱 **GIF → MP4 automático**   | GIFs grandes são transcodificados para MP4 H.264 (iOS Safari trava com GIFs animados pesados)                                      |
| 🔒 **Autenticação**           | Login por senha com tokens de sessão HMAC _stateless_ (90 dias), comparação em tempo constante                                     |
| 🗑️ **Lixeira**                | Exclusão suave (move para `.trash`), restaurar, esvaziar e exclusão em lote                                                        |
| 🔍 **Busca + favoritos**      | Busca com _debounce_, favoritos persistidos em `localStorage`                                                                      |
| 🎞️ **Slideshow**              | Apresentação em tela cheia com crossfade, autoplay de vídeo, navegação por teclado/toque                                           |
| 📲 **PWA + offline**          | Instalável na home screen, _service worker_ com cache _cache-first_ do app shell e thumbnails                                      |
| 🌐 **Acesso remoto**          | Cloudflare Tunnel — HTTPS público sem port forwarding                                                                              |

---

## 🏗️ Arquitetura

Um único binário Go embute todo o frontend (`go:embed`) e serve a API. Não há banco de dados — o estado vive em um **índice JSON persistido** e num **cache de thumbnails endereçado por conteúdo** no disco.

```mermaid
flowchart LR
    subgraph Cliente
        B["📱 Navegador / PWA<br/>(Alpine.js + Service Worker)"]
    end
    subgraph Internet
        CF["☁️ Cloudflare Tunnel<br/>(HTTPS público)"]
    end
    subgraph Servidor["🖥️ Host (PC / WSL2)"]
        direction TB
        MW["Middleware<br/>auth → gzip"]
        GO["⚙️ Servidor Go<br/>(net/http, sem framework)"]
        subgraph Disco["💾 HD externo (lento)"]
            MEDIA[("📂 Mídia<br/>~20k arquivos")]
            CACHE[("🗂️ Cache<br/>thumbs · index.json · LQIP · datas")]
        end
        MW --> GO
        GO -->|"lê original"| MEDIA
        GO <-->|"thumbs / índice"| CACHE
    end
    B <-->|HTTPS| CF <-->|http://localhost:8080| MW
```

### Componentes

- **`net/http` puro** — sem framework web. Roteamento por `ServeMux`, middlewares compostos manualmente (`auth(gzip(mux))`).
- **Cache de arquivos em memória** — slice protegido por `sync.RWMutex`; um canal `fileCacheReady` (via `sync.Once`) faz as requisições esperarem o primeiro scan sem _busy-waiting_.
- **Índice persistente** — snapshot JSON em disco para _cold start_ instantâneo.
- **Cache endereçado por conteúdo** — caminho do arquivo → `sha256` → nome do thumbnail/sidecar. Idempotente e à prova de colisão.

---

## 🚀 Otimizações & técnicas

Esta é a parte que vale a leitura. Cada item resolve um gargalo **medido**, não imaginado.

### 1. Cold start instantâneo: de 23 s → imediato

Um `WalkDir` sobre 20 mil arquivos num HD via drvfs levava **~23 segundos** — durante os quais a galeria ficava em branco. Solução: persistir o resultado do scan como `index.json` e, no boot, servir esse snapshot com **uma única leitura sequencial** (instantânea) enquanto o scan real roda em background e atualiza o cache.

```mermaid
sequenceDiagram
    participant U as Usuário
    participant S as Servidor
    participant D as Disco
    Note over S: boot
    S->>D: lê index.json (1 leitura sequencial)
    D-->>S: ~20k arquivos
    S->>S: cache pronto ✅ (instantâneo)
    U->>S: GET /api/files
    S-->>U: 200 (já responde)
    par em background
        S->>D: WalkDir completo (~23s)
        D-->>S: lista fresca
        S->>S: atualiza cache + regrava index.json
    end
```

### 2. Geração de thumbnails: lazy, _singleflight_ e à prova de travamento

Thumbnails (400px, filtro Catmull-Rom, JPEG q82) são gerados **sob demanda** na primeira visita e cacheados _immutable_ para sempre. Três truques tornam isso robusto:

```mermaid
flowchart TD
    A["GET /thumb/foto.jpg"] --> B{"cache existe?"}
    B -->|sim| C["serve do disco<br/>Cache-Control: immutable"]
    B -->|não| D{"já está sendo gerado?<br/>(inflight sync.Map)"}
    D -->|sim| E["aguarda o mesmo resultado<br/>(singleflight)"]
    D -->|não| F["adquire slot<br/>(genSem — limite GEN_WORKERS)"]
    F --> G["decodifica + redimensiona<br/>com timeout de 30s"]
    G -->|ok| C
    G -->|timeout/erro| H["redireciona pro original"]
```

- **Singleflight** (`inflight sync.Map` + `LoadOrStore`): 50 requisições simultâneas do mesmo thumbnail = **1 só** geração; as outras aguardam o resultado.
- **Limitador de concorrência** (`genSem`, configurável via `GEN_WORKERS`): controla o pico de RAM — cada JPEG grande decodifica para ~200 MB.
- **Timeout rígido de 30 s**: um arquivo gigante/corrompido nunca prende um worker para sempre; o slot é liberado mesmo que o decode ainda esteja rodando, então a fila continua andando.

### 3. _Blur-up_ LQIP — e o trade-off que **não** fizemos

A galeria usa LQIP (placeholder 20px borrado) que faz _fade-out_ quando o thumbnail real carrega. Mas embutir os LQIPs no scan significava ler **milhares de arquivinhos** do HD a cada boot → o scan voltava a levar minutos. Decisão consciente: **não** embutir LQIP no scan; o _fade-in_ do thumbnail já dá a sensação de fluidez. Um bom exemplo de quando _não_ otimizar.

### 4. Tuning de memória para sobreviver no WSL2

WSL2 tinha ~7 GB e _swapa_ para o SSD sob pressão (fritando o disco). O app se auto-limita:

| Variável             | Valor               | Por quê                                  |
| -------------------- | ------------------- | ---------------------------------------- |
| `GOMEMLIMIT`         | `1200MiB`–`2200MiB` | GC entra em ação antes de estourar a RAM |
| `GOGC`               | `40`–`50`           | GC mais agressivo, menor _footprint_     |
| `GEN_WORKERS`        | `2`–`3`             | menos decodes simultâneos = menor pico   |
| `mem_limit` (Docker) | `3g`                | teto rígido, nunca morto por OOM         |

### 5. GIF → MP4 para o iOS

O Safari do iOS decodifica cada frame de GIFs animados na memória e trava. GIFs são transcodificados para MP4 H.264 (`yuv420p`, dimensões pares, `+faststart`) que **transmite via range requests** e ocupa uma fração do tamanho.

### 6. Outras técnicas

- **Escritas atômicas** em todo lugar: grava em `*.tmp` + `os.Rename` (índice, thumbs, JPEGs) — sem arquivos corrompidos por crash no meio.
- **gzip seletivo** (`BestSpeed`): comprime JSON/HTML, pula mídia binária (já comprimida).
- **Binário único** via `go:embed` do frontend — deploy é copiar um arquivo.
- **Build mínimo**: multi-stage Docker, `CGO_ENABLED=0`, `-ldflags="-s -w"`, base Alpine.

---

## 🐞 Problemas reais que enfrentei (e como resolvi)

> A seção favorita dos recrutadores: debugging real, não tutorial.

| #   | Problema                                    | Diagnóstico                                            | Solução                                                                                                  |
| --- | ------------------------------------------- | ------------------------------------------------------ | -------------------------------------------------------------------------------------------------------- |
| 1   | Galeria em branco por ~23 s no boot         | `WalkDir` em 20k arquivos no HD via drvfs              | Índice JSON persistido + scan em background ([§1](#1-cold-start-instantâneo-de-23-s--imediato))          |
| 2   | Scan voltou a levar minutos                 | Leitura de milhares de LQIPs no scan                   | Parar de embutir LQIP no scan ([§3](#3-blur-up-lqip--e-o-trade-off-que-não-fizemos))                     |
| 3   | SSD "fritando", app morto por OOM           | Decode de imagem grande ~200 MB × workers; swap no SSD | `GOMEMLIMIT`/`GOGC` + limite de workers ([§4](#4-tuning-de-memória-para-sobreviver-no-wsl2))             |
| 4   | Vídeos pesados travavam workers para sempre | Decode/ffmpeg sem limite de tempo                      | `context.WithTimeout` + libera o slot do semáforo mesmo se o decode persistir                            |
| 5   | GIFs grandes travavam o iPhone              | Safari iOS decodifica todos os frames na RAM           | Transcode para MP4 streamável ([§5](#5-gif--mp4-para-o-ios))                                             |
| 6   | Sessões caíam a cada restart do container   | Sessões guardadas só em memória                        | Tokens HMAC _stateless_ + segredo de assinatura persistido em disco                                      |
| 7   | `panic` raro durante exclusão em lote       | Arquivo sumia entre o `WalkDir` e o `d.Info()`         | Guarda contra `info` nil — pula o arquivo que evaporou                                                   |
| 8   | Thumbnail repetido gerado N vezes sob carga | Sem coalescência de requisições                        | _Singleflight_ via `sync.Map` ([§2](#2-geração-de-thumbnails-lazy-singleflight-e-à-prova-de-travamento)) |

---

## 🔐 Segurança

- **Sessões HMAC stateless** — token `<expiry>.<HMAC-SHA256>`; nada guardado no servidor, sobrevive a restart. Segredo de 48 bytes gerado com `crypto/rand` e persistido (perm `0600`).
- **Comparação em tempo constante** (`crypto/subtle`) na senha e no token — sem _timing attacks_.
- **Anti-brute-force** — atraso de 500 ms em senha errada.
- **Cookie** `HttpOnly` + `Secure` + `SameSite=Lax`.
- **Proteção contra _path traversal_** — todo caminho passa por `safeJoin`, que confina o acesso à raiz da mídia.
- **Segredos fora do versionamento** — toda config (caminhos, senha, token do túnel) vem do `.env`, **nunca commitado** (veja `.env.example`).

---

## 🧰 Stack

**Backend:** Go 1.26 · `net/http` · [`disintegration/imaging`](https://github.com/disintegration/imaging) (redimensionamento) · [`rwcarlsen/goexif`](https://github.com/rwcarlsen/goexif) (datas EXIF) · `ffmpeg` (frames de vídeo, transcode)
**Frontend:** [Alpine.js](https://alpinejs.dev) · Tailwind (CDN) · Service Worker · IntersectionObserver · `localStorage`
**Infra:** Docker (multi-stage, Alpine) · Cloudflare Tunnel

---

## ▶️ Como rodar

### 🐳 Com Docker (recomendado)

A forma portátil — funciona em qualquer máquina sem instalar Go ou ffmpeg.

```bash
git clone https://github.com/Jeffinp/media-server.git
cd media-server
cp .env.example .env        # ajuste MEDIA_PATH e APP_PASSWORD
docker compose up -d
```

A galeria sobe em `http://localhost:8080`. O serviço `tunnel` imprime uma URL pública `*.trycloudflare.com` nos logs:

```bash
docker compose logs tunnel | grep trycloudflare
```

### 🧪 Nativo (WSL/Linux, modo dev)

Requer `go` e `cloudflared` instalados. Lê a config do `.env`:

```bash
cp .env.example .env        # ajuste os caminhos e a senha
./start.sh                  # compila, sobe servidor + túnel, mostra a URL
./stop.sh                   # encerra tudo
```

### ⚙️ Variáveis de ambiente

| Variável              | Padrão     | Descrição                                                       |
| --------------------- | ---------- | --------------------------------------------------------------- |
| `MEDIA_PATH`          | `./media`  | Pasta da biblioteca de mídia (montada em `/media` no container) |
| `THUMB_PATH`          | `./thumbs` | Cache de thumbnails/índice (fora da pasta de mídia)             |
| `APP_PASSWORD`        | _(vazio)_  | Senha de acesso. **Vazio = sem autenticação** (não recomendado) |
| `PORT`                | `8080`     | Porta do servidor (modo nativo)                                 |
| `RESCAN_MINUTES`      | `30`       | Intervalo de re-scan. `0` = só no boot                          |
| `PREGEN_THUMBS`       | `0`        | `1` = pré-gera thumbnails gentilmente em background             |
| `GEN_WORKERS`         | `3`        | Gerações de thumbnail simultâneas                               |
| `GOMEMLIMIT` / `GOGC` | —          | Tuning do GC do Go                                              |

---

## 🔌 API

| Método   | Rota                                      | Descrição                                 |
| -------- | ----------------------------------------- | ----------------------------------------- |
| `GET`    | `/api/files`                              | Lista a mídia (do cache em memória)       |
| `GET`    | `/thumb/{path}`                           | Thumbnail (gera sob demanda)              |
| `GET`    | `/media/{path}`                           | Arquivo original (suporta range requests) |
| `GET`    | `/gifvideo/{path}`                        | Versão MP4 de um GIF                      |
| `POST`   | `/login` · `/logout`                      | Autenticação                              |
| `GET`    | `/api/auth-config`                        | Informa se a auth está ligada             |
| `DELETE` | `/delete/{path}`                          | Move um arquivo para a lixeira            |
| `POST`   | `/api/batch-delete`                       | Exclusão em lote (≤ 5000)                 |
| `GET`    | `/api/trash`                              | Lista a lixeira                           |
| `POST`   | `/api/trash/restore` · `/api/trash/empty` | Restaurar / esvaziar                      |

---

## 📁 Estrutura

```
media-server/
├── main.go              # servidor inteiro (~1000 linhas, comentado)
├── static/              # frontend, embutido no binário via go:embed
│   ├── index.html       # galeria (Alpine.js)
│   ├── slideshow.html   # slideshow em tela cheia
│   ├── login.html       # tela de login
│   ├── sw.js            # service worker (offline/PWA)
│   └── manifest.json    # manifesto PWA
├── Dockerfile           # build multi-stage (Alpine + ffmpeg)
├── docker-compose.yml   # app + Cloudflare Tunnel
├── start.sh / stop.sh   # execução nativa no WSL
└── .env.example         # template de configuração
```

---

## 🗺️ Aprendizados

- Em I/O lento, **um índice persistido vale mais que qualquer micro-otimização de CPU**.
- _Singleflight_ + semáforo + timeout é o tripé que torna geração sob demanda confiável sob carga.
- A melhor otimização às vezes é **remover** trabalho (o caso do LQIP no scan).
- Saber as peculiaridades do cliente (Safari iOS + GIF) muda a arquitetura do servidor.

---

## 📄 Licença

MIT — sinta-se livre para estudar, usar e adaptar.

<div align="center">

Feito por [**Jeferson** (@Jeffinp)](https://github.com/Jeffinp) · [🇺🇸 English version](./README.en.md)

</div>
