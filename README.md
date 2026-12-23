# FAIF Scanner

**Version:** 26.4.1.1

Fork of [rdio-scanner](https://github.com/chuot/rdio-scanner) (v6.6.3) with audio-on-disk storage, bulk download, adjustable page size, and Radio Reference import.

## Requirements

- Go 1.26.12+
- Node.js 20 LTS
- GNU Make
- Python 3.10+ (for RR sidecar)

## Build

```bash
./build.sh           # build only (no restart)
./build.sh test      # build + restart test instance (port 3001)
./build.sh prod      # build + restart production (port 3000)
./build.sh both      # build + restart both
```

The Angular webapp is embedded into the Go binary at compile time via `//go:embed`. After any frontend change, both the Angular client and Go binary must be rebuilt.

## Services

| Service | Port | Description |
|---|---|---|
| `faif-scanner-go` | 3000 | Production instance |
| `faif-scanner-test` | 3001 | Test instance |
| `faif-rr-sidecar` | 8200 (localhost) | Radio Reference SOAP API proxy |

## Radio Reference Import (Optional)

Requires a RadioReference API key and Premium subscription.

1. Get API key at https://www.radioreference.com/account/api
2. Add to systemd override:
   ```bash
   sudo systemctl edit faif-scanner-go --force
   ```
   ```ini
   [Service]
   Environment="RR_APP_KEY=your-key-here"
   ```
3. Reload and restart:
   ```bash
   sudo systemctl daemon-reload
   sudo systemctl restart faif-scanner-go
   ```

## Environment Variables

| Variable | Required | Description |
|---|---|---|
| `RR_APP_KEY` | No | RadioReference API key (fallback for admin UI) |

## Behind a Reverse Proxy

Set `trusted_proxies` in `rdio-scanner.ini` (in the base directory), or the `-trusted_proxies` flag, to the addresses or networks of your proxies, separated by commas:

```ini
trusted_proxies = 192.0.2.10, 198.51.100.0/24
```

The client address is then taken from `X-Forwarded-For`: the last entry that is not itself a trusted proxy. Without this setting the header is ignored and every client behind the proxy is logged with the address of the proxy.

## Limits

| What | Limit |
|---|---|
| Call upload | 128 MiB and 100 form fields, answered with status 413 above that |
| Message from a listener | 1 MiB |
| Admin login | 3 failed attempts per address, then a ten minute delay |
| Admin session | 12 hours from the login, then a new login is needed |

A session also ends on logout, on a restart of the server, after five newer logins, and when the admin password is changed from another session. The command line client keeps its token in a file and needs a new `login` command after 12 hours as well.

## Modifications vs upstream rdio-scanner

- Audio stored on disk (`audio/YYYY/MM/DD/`) instead of SQLite blobs
- `audioPath` column in database for file references
- Bulk multi-file zip download (JSZip)
- Adjustable page size (10/25/50/75/100) with localStorage persistence
- Radio Reference API import via admin panel (trunked systems, conventional frequencies, agencies)
- RR API key management via environment variable or admin UI

## License

GNU General Public License v3.0 — see [LICENSE](LICENSE).
