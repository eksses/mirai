'use strict';

/**
 * Configuration for the web UI sidecar.
 * Everything is environment / flag driven — nothing here touches the
 * original CnC source or its configuration.
 */
function parseArgs(argv) {
  const args = { mock: false, port: null, help: false };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a === '--mock' || a === '-m' || a === '--demo') {
      args.mock = true;
    } else if (a === '--port' || a === '-p') {
      args.port = parseInt(argv[++i], 10);
    } else if (a.startsWith('--port=')) {
      args.port = parseInt(a.slice('--port='.length), 10);
    } else if (a === '--help' || a === '-h') {
      args.help = true;
    }
  }
  return args;
}

function num(v, dflt) {
  const n = parseInt(v, 10);
  return Number.isFinite(n) && n > 0 ? n : dflt;
}

function loadConfig(argv = process.argv.slice(2)) {
  const args = parseArgs(argv);
  const env = process.env;

  return {
    help: args.help,
    mock: args.mock || env.DEMO === '1' || env.DEMO === 'true',
    port: args.port || num(env.PORT, 8080),
    bindHost: env.BIND_HOST || '0.0.0.0',

    // Where the real CnC runs (overridden by the embedded mock in demo mode)
    cncHost: env.CNC_HOST || '127.0.0.1',
    cncTelnetPort: num(env.CNC_TELNET_PORT, 23),
    cncApiPort: num(env.CNC_API_PORT, 101),

    // Credentials for the read-only admin session (account must have admin=1)
    adminUser: env.ADMIN_USER || '',
    adminPass: env.ADMIN_PASS || '',

    // Optional: path to the CnC's stdout log (e.g. ./cnc 2>&1 | tee cnc.log)
    cncLog: env.CNC_LOG || '',

    refreshSec: num(env.REFRESH_SEC, 8),
    probeTimeoutMs: num(env.PROBE_TIMEOUT_MS, 2500),

    // Optional basic auth for the dashboard itself
    webuiUser: env.WEBUI_USER || '',
    webuiPass: env.WEBUI_PASS || '',

    publicDir: require('path').join(__dirname, '..', 'public'),
  };
}

const HELP = `
CnC Lab Console — read-only monitoring web UI for the Mirai CnC (lab use only)

Usage:
  node server.js [--mock] [--port N] [--help]

Modes:
  (default)   Live mode: connects to a running CnC as a read-only admin client.
  --mock      Demo mode: starts an embedded mock CnC and shows sample data.
              Nothing real is contacted or executed.

Environment:
  PORT               Web UI port                     (default 8080)
  BIND_HOST          Bind address                    (default 0.0.0.0)
  CNC_HOST           CnC telnet/API host             (default 127.0.0.1)
  CNC_TELNET_PORT    CnC telnet port (bots/admin)    (default 23)
  CNC_API_PORT       CnC API port                    (default 101)
  ADMIN_USER         Admin console username          (read-only session)
  ADMIN_PASS         Admin console password          (account needs admin=1)
  CNC_LOG            Optional CnC stdout log path to tail
  REFRESH_SEC        Status refresh interval         (default 8)
  WEBUI_USER/PASS    Optional basic auth for this dashboard
  DEMO=1             Same as --mock

The UI only ever sends the read-only "botcount" status command to the CnC.
It never launches attacks and exposes no command-execution endpoint.
`.trim();

module.exports = { loadConfig, parseArgs, HELP };
