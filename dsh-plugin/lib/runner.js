'use strict';

const { spawn } = require('child_process');

/**
 * Creates a fail-open CLI dispatcher that pipes normalized JSON to
 * `qoder-codecount hook <event>`. Errors and timeouts are swallowed so
 * telemetry can never block or break a DeepSeek Harness session.
 */
function createCliDispatcher(opts) {
  const timeoutMs = opts.timeoutMs > 0 ? opts.timeoutMs : 5000;
  const log = opts.log || ((msg) => {
    if (opts.debug) {
      process.stderr.write(`[qoder-codecount-dsh] ${msg}\n`);
    }
  });

  return (event, payload) => {
    return new Promise((resolve) => {
      let settled = false;
      const done = () => {
        if (!settled) {
          settled = true;
          resolve();
        }
      };

      let child;
      try {
        child = spawn(opts.cliPath, ['hook', event], {
          stdio: ['pipe', 'ignore', opts.debug ? 'pipe' : 'ignore'],
          windowsHide: true,
        });
      } catch (err) {
        log(`spawn failed for ${event}: ${String(err)}`);
        done();
        return;
      }

      const timer = setTimeout(() => {
        log(`hook ${event} timed out after ${timeoutMs}ms`);
        try {
          child.kill();
        } catch {
          // Ignore kill failures on already-exited processes.
        }
        done();
      }, timeoutMs);
      if (typeof timer.unref === 'function') {
        timer.unref();
      }

      if (opts.debug && child.stderr) {
        let errText = '';
        child.stderr.on('data', (chunk) => {
          if (errText.length < 4096) {
            errText += chunk.toString('utf8');
          }
        });
        child.on('close', (code) => {
          clearTimeout(timer);
          if (code !== 0 && errText.trim()) {
            log(`hook ${event} exited ${code}: ${errText.trim()}`);
          }
          done();
        });
      } else {
        child.on('close', () => {
          clearTimeout(timer);
          done();
        });
      }

      child.on('error', (err) => {
        clearTimeout(timer);
        log(`hook ${event} process error: ${String(err)}`);
        done();
      });

      try {
        if (child.stdin) {
          child.stdin.on('error', () => {
            // Ignore EPIPE if CLI exits early (e.g., read-only fast path).
          });
          child.stdin.end(JSON.stringify(payload));
        }
      } catch (err) {
        clearTimeout(timer);
        log(`hook ${event} stdin write failed: ${String(err)}`);
        done();
      }
    });
  };
}

module.exports = {
  createCliDispatcher,
};
