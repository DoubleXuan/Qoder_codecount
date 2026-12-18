import * as fs from 'fs';
import * as vscode from 'vscode';

export interface CompletionPayload {
  file_path: string;
  start_line: number;
  end_line: number;
  shift_from_line?: number;
  line_delta?: number;
  revision_group?: number;
  text: string;
  model_name?: string;
  source?: string;
  inferred?: boolean;
  timestamp?: string;
}

/**
 * Optional log-based adapter for environments where Qoder CN writes structured
 * completion-acceptance records to a local log file.
 */
export function startLogWatcher(
  logPath: string,
  onEvent: (ev: CompletionPayload) => void,
  log: (msg: string) => void
): vscode.Disposable | undefined {
  if (!fs.existsSync(logPath)) {
    log(`[logWatcher] log file not found: ${logPath}`);
    return undefined;
  }

  let offset = fs.statSync(logPath).size;

  const watcher = fs.watch(logPath, () => {
    try {
      const stat = fs.statSync(logPath);
      if (stat.size < offset) {
        offset = 0; // Log rotated
      }
      if (stat.size === offset) {
        return;
      }
      const len = stat.size - offset;
      const buf = Buffer.alloc(len);
      const fd = fs.openSync(logPath, 'r');
      fs.readSync(fd, buf, 0, len, offset);
      fs.closeSync(fd);
      offset = stat.size;

      const lines = buf.toString('utf8').split(/\r?\n/);
      for (const line of lines) {
        const trimmed = line.trim();
        if (!trimmed.startsWith('{')) {
          continue;
        }
        try {
          const obj = JSON.parse(trimmed);
          const evType = String(obj.event || obj.type || '').toLowerCase();
          if (
            (evType.includes('completion') && evType.includes('accept')) ||
            evType === 'nes_accepted'
          ) {
            const filePath = obj.file_path || obj.filePath || obj.path;
            const text = obj.text || obj.code || obj.content;
            if (filePath && text) {
              onEvent({
                file_path: String(filePath),
                start_line: Number(obj.start_line || obj.line || 1),
                end_line: Number(obj.end_line || obj.line || 1),
                text: String(text),
                model_name: obj.model || obj.model_name || '',
                source: 'completion',
                timestamp: new Date().toISOString(),
              });
            }
          }
        } catch {
          // Ignore non-JSON or unrelated log lines
        }
      }
    } catch (err) {
      log(`[logWatcher] read error: ${String(err)}`);
    }
  });

  log(`[logWatcher] watching ${logPath}`);
  return {
    dispose: () => watcher.close(),
  };
}
