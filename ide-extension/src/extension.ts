import * as fs from 'fs';
import * as os from 'os';
import * as path from 'path';
import * as vscode from 'vscode';
import { spawn } from 'child_process';
import { startLogWatcher, CompletionPayload } from './logWatcher';

// Suppress edits during a save, not genuine completions accepted afterwards.
const SAVE_SUPPRESS_MS = 1500;
const PASTE_FORMAT_SUPPRESS_MS = 800;
const SELECTION_TTL_MS = 30000;
const FLUSH_DEBOUNCE_MS = 80;
const MAX_RECENT_SELECTIONS = 16;
const MAX_BASELINE_LINES = 20000;

interface SelectionRecord {
  compact: string;
  uri: string;
  ts: number;
}

let outputChannel: vscode.OutputChannel | undefined;
let pendingEvents: Promise<CompletionPayload[]>[] = [];
let flushTimer: NodeJS.Timeout | undefined;
let lastFlush = Promise.resolve();
let evalChain = Promise.resolve();
let nextRevisionGroup = 1;
const recentSelections: SelectionRecord[] = [];

// Keep the saved/pasted text only for the short window in which a formatter can
// arrive after onDidSave or formatOnPaste. A missing baseline means save is active.
const saves = new Map<string, {timer: NodeJS.Timeout; baseline?: string}>();
const pastes = new Map<string, {timer: NodeJS.Timeout; baseline: string; expiresAt: number}>();

function readBoundedDocText(doc: vscode.TextDocument): string | undefined {
  if (doc.lineCount > MAX_BASELINE_LINES) { return undefined; }
  const text = doc.getText();
  return text.length <= 500000 ? text : undefined;
}

function trackSave(doc: vscode.TextDocument, completed: boolean): void {
  if (pendingEvents.length > 0) {
    if (flushTimer) { clearTimeout(flushTimer); flushTimer = undefined; }
    void flushNow();
  }
  if (doc.uri.scheme !== 'file' || !vscode.workspace.getConfiguration('qoderCodecount').get<boolean>('enabled', true)) { return; }
  const key = doc.uri.toString();
  clearTimeout(saves.get(key)?.timer);
  const baseline = completed ? readBoundedDocText(doc) : undefined;
  if (completed && baseline === undefined) {
    saves.delete(key);
    return;
  }
  saves.set(key, {timer: setTimeout(() => saves.delete(key), SAVE_SUPPRESS_MS), baseline});
}

function trackPasteText(uriKey: string, text: string): void {
  if (text.length > 500000) { return; }
  clearTimeout(pastes.get(uriKey)?.timer);
  pastes.set(uriKey, {
    timer: setTimeout(() => pastes.delete(uriKey), PASTE_FORMAT_SUPPRESS_MS),
    baseline: text,
    expiresAt: Date.now() + PASTE_FORMAT_SUPPRESS_MS,
  });
}

function recordSelection(uriKey: string, text: string): void {
  const compact = text.replace(/\s+/g, '');
  if (compact.length < 8 || compact.length > 200000) { return; }
  const now = Date.now();
  for (let i = recentSelections.length - 1; i >= 0; i--) {
    if (now - recentSelections[i].ts > SELECTION_TTL_MS ||
        (recentSelections[i].compact === compact && recentSelections[i].uri === uriKey)) {
      recentSelections.splice(i, 1);
    }
  }
  recentSelections.unshift({compact, uri: uriKey, ts: now});
  if (recentSelections.length > MAX_RECENT_SELECTIONS) {
    recentSelections.pop();
  }
}

function hasFreshSelection(insertedCompact: string): boolean {
  const now = Date.now();
  for (let i = recentSelections.length - 1; i >= 0; i--) {
    if (now - recentSelections[i].ts > SELECTION_TTL_MS) {
      recentSelections.splice(i, 1);
      continue;
    }
    if (matchesCopiedText(insertedCompact, recentSelections[i].compact)) {
      return true;
    }
  }
  return false;
}

function matchesCopiedText(inserted: string, copied: string): boolean {
  if (!copied) { return false; }
  // Match exact (modulo whitespace) or IDE smart-paste trimming overlapping prefix/suffix braces.
  return inserted === copied ||
    (inserted.length >= 16 && copied.includes(inserted)) ||
    (copied.length >= 16 && inserted.includes(copied) && inserted.length <= copied.length + 8);
}

// Detect verbatim duplication of an existing code block in the same document
// (covers Remote SSH when headless clipboard is empty, Shift+Alt+Down/Up, Alt-drag, and Vim yank/put).
function isNearbyDocumentDuplicate(doc: vscode.TextDocument, startLine1: number, endLine1: number, fullText: string, insertedRaw: string): boolean {
  const start0 = Math.max(0, startLine1 - 1);
  const end0 = Math.min(doc.lineCount - 1, endLine1 - 1);
  const compact = fullText.replace(/\s+/g, '');
  if (!compact) { return false; }

  // Single-line Shift+Alt+Down / Shift+Alt+Up / yyp: newline-delimited duplicate of adjacent line
  if (start0 === end0 && insertedRaw.includes('\n') && compact.length >= 20) {
    if (start0 > 0 && doc.lineAt(start0 - 1).text.replace(/\s+/g, '') === compact) { return true; }
    if (end0 + 1 < doc.lineCount && doc.lineAt(end0 + 1).text.replace(/\s+/g, '') === compact) { return true; }
  }

  // Multi-line block copy-paste: >= 3 substantive alphanumeric lines (>= 40 non-whitespace chars)
  // already existing verbatim outside [start0..end0] within a ±400-line neighborhood.
  const lines = fullText.split('\n');
  const substantiveLines = lines.filter(l => /[A-Za-z0-9_\u4e00-\u9fa5]/.test(l)).length;
  if (substantiveLines < 3 || compact.length < 40) {
    return false;
  }
  const winBeforeStart = Math.max(0, start0 - 400);
  let beforeCompact = '';
  for (let i = winBeforeStart; i < start0; i++) {
    beforeCompact += doc.lineAt(i).text.replace(/\s+/g, '');
  }
  if (beforeCompact.includes(compact)) {
    return true;
  }
  const winAfterEnd = Math.min(doc.lineCount - 1, end0 + 400);
  let afterCompact = '';
  for (let i = end0 + 1; i <= winAfterEnd; i++) {
    afterCompact += doc.lineAt(i).text.replace(/\s+/g, '');
  }
  return afterCompact.includes(compact);
}

function isRangeFormatting(rangeOffset: number, rangeLength: number, changeText: string, baseline?: string): boolean {
  if (baseline === undefined || !rangeLength) { return false; }
  const prior = baseline.slice(rangeOffset, rangeOffset + rangeLength);
  // Allow formatter-added terminators and trailing commas, not a substantive
  // replacement (NES) or a new insertion (Tab) immediately after saving/pasting.
  return formattingKey(prior) === formattingKey(changeText);
}

function isSaveFormatting(change: vscode.TextDocumentContentChangeEvent, baseline?: string): boolean {
  return isRangeFormatting(change.rangeOffset, change.rangeLength, change.text, baseline);
}

function formattingKey(text: string): string {
  // Preserve whitespace and escapes inside quoted literals.
  let key = '', quote = '';
  for (let i = 0; i < text.length; i++) {
    const c = text[i];
    if (quote) {
      key += c;
      if (c === quote) { quote = ''; }
      else if (c === '\\' && i + 1 < text.length) { key += text[++i]; }
      continue;
    }
    if (/\s/.test(c)) { continue; }
    if (c === '"' || c === "'" || c === '`') { quote = c; }
    if (c === ',' || c === ';') {
      let next = i + 1;
      while (next < text.length && /\s/.test(text[next])) { next++; }
      if (next === text.length || ']})'.includes(text[next])) { continue; }
    }
    key += c;
  }
  return key;
}

export function activate(context: vscode.ExtensionContext): void {
  outputChannel = vscode.window.createOutputChannel('Qoder CodeCount');
  context.subscriptions.push(outputChannel);

  // Track recent editor selections in-process so copying existing AI code in the IDE
  // is recognized even over headless Linux Remote SSH where OS clipboard RPC is empty/unavailable.
  if (typeof vscode.window.onDidChangeTextEditorSelection === 'function') {
    context.subscriptions.push(
      vscode.window.onDidChangeTextEditorSelection(e => {
        const uriKey = e.textEditor.document.uri?.toString?.() ?? '';
        for (const sel of e.selections) {
          if (!sel.isEmpty) {
            recordSelection(uriKey, e.textEditor.document.getText(sel));
          }
        }
      })
    );
  }

  // Suppress format-on-save edits right around save events
  context.subscriptions.push(
    vscode.workspace.onWillSaveTextDocument(e => trackSave(e.document, false)),
    vscode.workspace.onDidSaveTextDocument(doc => trackSave(doc, true))
  );

  // Main inline completion listener
  context.subscriptions.push(
    vscode.workspace.onDidChangeTextDocument((event) => {
      const cfg = vscode.workspace.getConfiguration('qoderCodecount');
      if (!cfg.get<boolean>('enabled', true)) {
        return;
      }

      const doc = event.document;
      if (doc.uri.scheme !== 'file') {
        return;
      }

      if (!event.contentChanges.length) { return; }
      const uriKey = doc.uri.toString();
      const save = saves.get(uriKey);
      const baseline = save?.baseline;
      let cachedDocText: string | undefined;
      let docTextLoaded = false;
      const getSafeDocText = (): string | undefined => {
        if (!docTextLoaded) {
          docTextLoaded = true;
          cachedDocText = readBoundedDocText(doc);
        }
        return cachedDocText;
      };
      // Range offsets always refer to the immediately preceding document; only materialize
      // full text during an active 1.5s post-save window or when a completion/paste candidate matches (#17).
      if (save && baseline !== undefined) {
        const updated = getSafeDocText();
        if (updated !== undefined) { save.baseline = updated; } else { saves.delete(uriKey); }
      }

      // Undo/redo is evidence about an existing snapshot, not a new completion.
      if (event.reason === vscode.TextDocumentChangeReason.Undo ||
          event.reason === vscode.TextDocumentChangeReason.Redo) {
        recordRevision(event);
        return;
      }
      if (!cfg.get<boolean>('inferCompletions', true) || (save && baseline === undefined)) { return; }

      // Allow multi-hunk AI edits (e.g. Qoder IDE Chat "Apply", Inline Edit Ctrl+I, or multi-block edits);
      // only skip huge batch counts (> 250) or pure whitespace/formatting-only batches.
      if (event.contentChanges.length > 250) {
        return;
      }
      // Exclude multi-cursor typing, Ctrl+H Replace All, and F2 Rename Symbol (2+ hunks inserting identical text)
      if (event.contentChanges.length >= 2 && isIdenticalMultiEdit(event.contentChanges)) {
        return;
      }
      if (event.contentChanges.length > 5 && isFormattingOnlyBatch(event.contentChanges)) {
        return;
      }

      const minChars = cfg.get<number>('minCompletionChars', 8);

      // Filter candidate changes and synchronously capture resulting full document lines
      // BEFORE awaiting clipboard RPC (so subsequent edits during async await don't mutate `doc`).
      // Note: post-paste formatOnPaste check runs sequentially inside evalChain so slow Remote SSH
      // clipboard reads always establish paste baselines BEFORE subsequent format edits are judged (#6B).
      const candidateSet = new Set(event.contentChanges.filter(c =>
        isLikelyCompletion(c, minChars) && !isSaveFormatting(c, baseline)));
      if (candidateSet.size === 0) {
        return;
      }

      interface CapturedCandidate {
        inserted: string;
        fullText: string;
        startLine1: number;
        endLine1: number;
        shiftFromLine1: number;
        lineDelta: number;
        rangeOffset: number;
        rangeLength: number;
        changeText: string;
        syncDuplicate: boolean;
      }
      const captured: CapturedCandidate[] = [];
      for (const {change, inserted, postStartLine0, breaks} of mappedChanges(event)) {

        if (!candidateSet.has(change)) {
          continue;
        }
        if (!inserted.trim()) {
          continue;
        }
        // Newline-only ends may be adjacent human lines. Only expand rows
        // that actually received non-whitespace content from this change.
        const fragments = inserted.split('\n');
        const first = fragments.findIndex(f => f.trim().length > 0);
        let last = fragments.length - 1;
        while (last > first && !fragments[last].trim()) { last--; }
        const fullLines = fragments.slice(first, last + 1).map((f, i) => {
          const ln = postStartLine0 + first + i;
          return f.trim() && ln < doc.lineCount ? doc.lineAt(ln).text : '';
        });
        const fullText = fullLines.join('\n');
        const startLine1 = postStartLine0 + first + 1;
        const endLine1 = postStartLine0 + last + 1;

        const removedLines = change.range.end.line - change.range.start.line;
        const lineDelta = breaks - removedLines;
        const pureInsertBeforeLine = change.range.start.character === 0 && change.range.end.character === 0 &&
          removedLines === 0 && inserted.endsWith('\n');
        const shiftFromLine1 = pureInsertBeforeLine ? postStartLine0 + 1 : postStartLine0 + removedLines + 2;

        const syncDuplicate = isNearbyDocumentDuplicate(doc, startLine1, endLine1, fullText, inserted);
        captured.push({
          inserted, fullText, startLine1, endLine1, shiftFromLine1, lineDelta,
          rangeOffset: change.rangeOffset, rangeLength: change.rangeLength, changeText: change.text,
          syncDuplicate,
        });
      }

      if (captured.length === 0) {
        return;
      }

      const timestamp = new Date().toISOString();
      const filePath = doc.uri.fsPath;
      const safeDocText = getSafeDocText();
      // Kick off clipboard read immediately (allowing overlapping reads), while evaluating
      // paste baselines sequentially in arrival order so immediate formatOnPaste waits for the paste verdict (#6B).
      const clipPromise = readClipboard();
      const batchPromise = evalChain.then(async () => {
        const activePaste = pastes.get(uriKey);
        const pasteBaseline = activePaste && activePaste.expiresAt > Date.now() ? activePaste.baseline : undefined;
        if (activePaste && pasteBaseline !== undefined && safeDocText !== undefined) {
          activePaste.baseline = safeDocText;
        }
        const clip = await clipPromise;
        const out: CompletionPayload[] = [];
        let detectedPaste = false;
        for (const item of captured) {
          if (isRangeFormatting(item.rangeOffset, item.rangeLength, item.changeText, pasteBaseline)) {
            continue;
          }
          const insertedCompact = item.inserted.replace(/\s+/g, '');
          // Only fall back to recent editor selections when OS clipboard is empty/unavailable (headless SSH),
          // so selecting code in another file without copying never blocks genuine completions (#6A).
          if (item.syncDuplicate ||
              matchesCopiedText(insertedCompact, clip) ||
              (!clip && hasFreshSelection(insertedCompact))) {
            detectedPaste = true;
            continue;
          }
          const payload: CompletionPayload = {
            file_path: filePath, start_line: item.startLine1, end_line: item.endLine1,
            text: item.fullText, source: 'completion', inferred: true, timestamp,
          };
          if (item.lineDelta !== 0) {
            payload.shift_from_line = item.shiftFromLine1;
            payload.line_delta = item.lineDelta;
          }
          out.push(payload);
        }
        if (detectedPaste && safeDocText !== undefined) {
          trackPasteText(uriKey, safeDocText);
        }
        return out;
      });
      evalChain = batchPromise.then(() => undefined, () => undefined);
      enqueueBatch(batchPromise);
    })
  );

  // Optional exact log watcher adapter
  const logPath = vscode.workspace.getConfiguration('qoderCodecount').get<string>('logWatchPath', '');
  if (logPath) {
    const watcher = startLogWatcher(logPath, enqueueEvent, (msg) => outputChannel?.appendLine(msg));
    if (watcher) {
      context.subscriptions.push(watcher);
    }
  }

  outputChannel.appendLine('Qoder CodeCount completion tracker activated.');
}

export function deactivate(): Promise<void> {
  clearTimeout(flushTimer);
  return flushNow().finally(() => {
    for (const save of saves.values()) { clearTimeout(save.timer); }
    saves.clear();
    for (const paste of pastes.values()) { clearTimeout(paste.timer); }
    pastes.clear();
    recentSelections.length = 0;
  });
}

async function readClipboard(): Promise<string> {
  // A stalled remote clipboard must not block all subsequent revisions.
  let timer: NodeJS.Timeout | undefined;
  try {
    const timeout = new Promise<string>(resolve => { timer = setTimeout(() => resolve(''), 2000); });
    const text = await Promise.race([vscode.env.clipboard.readText(), timeout]);
    return text.replace(/\s+/g, '');
  } catch {
    return ''; // Clipboard unavailable in headless sessions.
  } finally {
    clearTimeout(timer);
  }
}

// VS Code ranges refer to the old document, while lineAt reads the new one.
function* mappedChanges(event: vscode.TextDocumentChangeEvent) {
  const sorted = [...event.contentChanges].sort((a, b) =>
    a.range.start.line - b.range.start.line || a.range.start.character - b.range.start.character);
  let delta = 0;
  for (const change of sorted) {
    const inserted = change.text.replace(/\r\n/g, '\n');
    const {start, end} = change.range;
    const postStartLine0 = Math.max(0, Math.min(event.document.lineCount - 1, start.line + delta));
    const breaks = inserted.split('\n').length - 1;
    delta += breaks - (end.line - start.line);
    yield {change, inserted, postStartLine0, breaks};
  }
}

function recordRevision(event: vscode.TextDocumentChangeEvent): void {
  const doc = event.document;
  const undo = event.reason === vscode.TextDocumentChangeReason.Undo;
  const revGroup = nextRevisionGroup++;
  for (const {change, inserted, postStartLine0, breaks} of mappedChanges(event)) {
    const {start, end} = change.range;
    const multilineDelete = !inserted && end.line > start.line;
    // Removing "line\n" exposes the next line. Removing "\nline" leaves
    // the preceding line intact. Neither neighbor was actually restored.
    const untouchedSuffix = multilineDelete && start.character === 0 && end.character === 0;
    const untouchedPrefix = start.character > 0 && doc.lineAt(postStartLine0).text.length === start.character &&
      (multilineDelete || inserted.startsWith('\n'));
    const first = untouchedPrefix ? 1 : 0;
    const last = untouchedSuffix ? -1 : breaks - (inserted.endsWith('\n') ? 1 : 0);
    const restored: string[] = [];
    for (let i = first; i <= last && postStartLine0 + i < doc.lineCount; i++) {
      restored.push(doc.lineAt(postStartLine0 + i).text);
    }
    // Undo withdraws evidence at pre-edit positions; Redo returns it to
    // the post-edit positions originally recorded by the completion event.
    const startLine = (undo ? start.line : postStartLine0) + first + 1;
    const removedEnd = end.line + (end.character > 0 ? 1 : 0);
    const endLine = Math.max(startLine, undo || multilineDelete ? removedEnd : 0, startLine + restored.length - 1);
    const removedLines = end.line - start.line;
    const lineDelta = breaks - removedLines;
    const payload: CompletionPayload = {
      file_path: doc.uri.fsPath, start_line: startLine, end_line: endLine,
      text: restored.join('\n'), source: undo ? 'undo' : 'redo',
      revision_group: revGroup,
    };
    if (lineDelta !== 0) {
      const pureInsertBefore = start.character === 0 && end.character === 0 && removedLines === 0 && inserted.endsWith('\n');
      payload.shift_from_line = pureInsertBefore
        ? postStartLine0 + 1
        : (undo ? removedEnd + 1 : postStartLine0 + removedLines + 2);
      payload.line_delta = lineDelta;
    }
    enqueueEvent(payload);
  }
}

function isIdenticalMultiEdit(changes: readonly vscode.TextDocumentContentChangeEvent[]): boolean {
  const nonEmpty = changes.map((c) => c.text.trim()).filter((t) => t.length > 0);
  if (nonEmpty.length < 2) {
    return false;
  }
  const first = nonEmpty[0];
  return nonEmpty.every((t) => t === first);
}

function isFormattingOnlyBatch(changes: readonly vscode.TextDocumentContentChangeEvent[]): boolean {
  // If every hunk only inserts whitespace or <= 2 punctuation chars (e.g. trailing commas/semicolons),
  // treat the multi-hunk batch as a code formatter rather than AI code generation.
  for (const c of changes) {
    const compact = c.text.replace(/\s+/g, '');
    if (compact.length > 2 && /[A-Za-z0-9_\u4e00-\u9fa5]/.test(compact)) {
      return false;
    }
  }
  return true;
}

function isLikelyCompletion(change: vscode.TextDocumentContentChangeEvent, minChars: number): boolean {
  const text = change.text;
  if (!text) {
    return false;
  }
  const trimmed = text.trim();
  if (trimmed.length === 0) {
    // Pure whitespace / indentation / newline
    return false;
  }

  // Safety cap against multi-megabyte binary/generated reloads
  if (text.length > 500000) {
    return false;
  }

  const isMultiLine = text.includes('\n');
  if (isMultiLine) {
    // Multi-line non-whitespace insertion (that isn't a paste) is a strong Tab/NES completion signal
    return trimmed.length >= 4;
  }

  // Do not infer a completion from a single IME composition. Allow short
  // code-shaped suffixes, but never ordinary single-key or auto-pair edits.
  if (/^[\p{Script=Han}\p{P}\s]+$/u.test(trimmed)) { return false; }
  return trimmed.length >= minChars || (minChars === 8 && trimmed.length >= 4 &&
    /^(?:true|false|null|nil|[A-Za-z_]\w*\(\));?$/.test(trimmed));
}

function enqueueEvent(ev: CompletionPayload): void {
  enqueueBatch(Promise.resolve([ev]));
}

function enqueueBatch(batch: Promise<CompletionPayload[]>): void {
  pendingEvents.push(batch);
  if (flushTimer) {
    clearTimeout(flushTimer);
  }
  flushTimer = setTimeout(flushNow, FLUSH_DEBOUNCE_MS);
}

function resolveCliPath(): string {
  const configured = vscode.workspace
    .getConfiguration('qoderCodecount')
    .get<string>('cliPath', 'qoder-codecount');

  if (configured && configured !== 'qoder-codecount') {
    return configured;
  }

  // Probe standard install locations so non-interactive Remote SSH sessions find the binary
  // even when ~/.bashrc isn't sourced.
  const candidates: string[] = [];
  if (process.platform === 'win32') {
    if (process.env.LOCALAPPDATA) {
      candidates.push(path.join(process.env.LOCALAPPDATA, 'qoder-codecount', 'qoder-codecount.exe'));
    }
  } else {
    candidates.push(
      path.join(os.homedir(), '.local', 'bin', 'qoder-codecount'),
      '/usr/local/bin/qoder-codecount',
      '/usr/bin/qoder-codecount'
    );
  }
  for (const c of candidates) {
    try {
      if (fs.existsSync(c)) {
        return c;
      }
    } catch {
      // ignore
    }
  }
  return 'qoder-codecount';
}

function flushNow(): Promise<void> {
  if (!pendingEvents.length) { return lastFlush; }
  const pending = pendingEvents;
  pendingEvents = [];
  // Serialize CLI writes across debounce windows as well as within a batch.
  lastFlush = lastFlush.then(async () => {
    const batch = (await Promise.all(pending)).flat();
    if (!batch.length) { return; }
    const cliPath = resolveCliPath();
    await new Promise<void>((resolve, reject) => {
      const child = spawn(cliPath, ['record-completion'], {
        stdio: ['pipe', 'ignore', 'ignore'], windowsHide: true, timeout: 30000,
      });
      child.on('error', reject);
      child.on('close', code => code === 0 ? resolve() : reject(new Error(`${cliPath} exited with ${code}`)));
      child.stdin.on('error', err => outputChannel?.appendLine(`[warn] stdin: ${err.message}`));
      child.stdin.end(JSON.stringify(batch));
    });
  }).catch(err => { outputChannel?.appendLine(`[warn] flush error: ${String(err)}`); });
  return lastFlush;
}
