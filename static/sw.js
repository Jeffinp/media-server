const CACHE = 'media-v6'
const FILE_LIST_TTL = 5 * 60 * 1000 // 5 min

self.addEventListener('install', () => self.skipWaiting())
self.addEventListener('activate', e => e.waitUntil(
  caches.keys().then(keys =>
    Promise.all(keys.filter(k => k !== CACHE).map(k => caches.delete(k)))
  ).then(() => clients.claim())
))

self.addEventListener('fetch', e => {
  const { pathname } = new URL(e.request.url)

  // Never cache auth/trash/mutations — always hit network
  if (pathname.startsWith('/login') || pathname.startsWith('/logout') ||
      pathname.startsWith('/api/trash') || pathname.startsWith('/api/batch-delete') ||
      pathname.startsWith('/delete/') || pathname === '/api/auth-config') {
    return
  }

  // File list: stale-while-revalidate with 5-min TTL
  if (pathname === '/api/files') {
    e.respondWith(staleWhileRevalidate(e.request, FILE_LIST_TTL))
    return
  }

  // Thumbnails: cache-first, immutable
  if (pathname.startsWith('/thumb/')) {
    e.respondWith(cacheFirst(e.request))
    return
  }

  // Static app shell: cache-first
  if (pathname === '/' || pathname.endsWith('.html') || pathname.endsWith('.js')) {
    e.respondWith(cacheFirst(e.request))
    return
  }
})

async function cacheFirst(req) {
  const cached = await caches.match(req)
  if (cached) return cached
  const res = await fetch(req)
  if (res.ok) {
    const cache = await caches.open(CACHE)
    cache.put(req, res.clone())
  }
  return res
}

async function staleWhileRevalidate(req, ttl) {
  const cache = await caches.open(CACHE)
  const cached = await cache.match(req)

  if (cached) {
    const age = Date.now() - parseInt(cached.headers.get('x-sw-cached') || '0')
    if (age < ttl) return cached

    // stale: serve cached AND refresh in background
    fetch(req).then(res => {
      if (res.ok) cache.put(req, addTimestamp(res.clone()))
    })
    return cached
  }

  const res = await fetch(req)
  if (res.ok) cache.put(req, addTimestamp(res.clone()))
  return res
}

function addTimestamp(res) {
  const headers = new Headers(res.headers)
  headers.set('x-sw-cached', Date.now().toString())
  return new Response(res.body, { status: res.status, statusText: res.statusText, headers })
}
