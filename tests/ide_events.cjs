// Run after compiling ide-extension. No editor or real clipboard required.
const assert = require('node:assert/strict');
const test = require('node:test');
const Module = require('node:module');
const load = Module._load;
let infer = true;
let change, willSave, didSave, selectionChange, clipboard, sent = [];
const vscode = {
  workspace: {
    onWillSaveTextDocument(fn) { willSave = fn; }, onDidSaveTextDocument(fn) { didSave = fn; },
    onDidChangeTextDocument(fn) { change = fn; },
    getConfiguration() { return {get: (name, fallback) => name === "inferCompletions" ? infer : fallback}; }
  },
  env: {clipboard: {readText: async () => clipboard}},
  window: {
    createOutputChannel: () => ({appendLine() {}}),
    onDidChangeTextEditorSelection(fn) { selectionChange = fn; }
  },
  TextDocumentChangeReason: {Undo: 1, Redo: 2}
};
const {EventEmitter} = require('node:events');
const child = {spawn() {
  const process = new EventEmitter();
  process.stdin = new EventEmitter();
  process.stdin.end = data => {
    sent.push(...JSON.parse(data));
    process.emit('close', 0);
  };
  return process;
}};
let extension;
try {
  Module._load = function (id, ...args) {
    if (id === 'vscode') return vscode;
    if (id === 'child_process') return child;
    return load.call(this, id, ...args);
  };
  extension = require('../ide-extension/out/extension.js');
} finally { Module._load = load; }
extension.activate({subscriptions: []});
function doc(full) {
  const lines = full.split(/\r?\n/);
  const uri = {scheme: 'file', fsPath: '/fixture.ts', toString: () => 'file:///fixture.ts'};
  return {uri, lineCount: lines.length, lineAt: i => ({text: lines[i]}), getText: () => full};
}
function hunk(text, start = [0,0], end = start) {
  const pos = ([line, character]) => ({line, character});
  return {text, range: {start: pos(start), end: pos(end)}, rangeOffset: start[1], rangeLength: end[1] - start[1]};
}
async function flush() {
  await extension.deactivate();
  return sent.splice(0).map(e => [e.start_line, e.end_line, e.text, e.source]);
}
async function edit(text, full, clip = '', reason, start, end) {
  clipboard = clip;
  await change({reason, document: doc(full), contentChanges: [hunk(text, start, end)]});
  return flush();
}
test('newline boundaries exclude existing text', async () => {
  assert.deepEqual(await edit('\nlog.info(42);','manual();\nlog.info(42);'), [[2,2,'log.info(42);','completion']]);
  assert.deepEqual(await edit('log.info(42);\n','log.info(42);\nmanual();'), [[1,1,'log.info(42);','completion']]);
});
test('single-line suffixes use final line; explicit paste and IME ignored', async () => {
  assert.deepEqual(await edit('false;', 'return false;'), [[1,1,'return false;','completion']]);
  assert.deepEqual(await edit('copyLine();','  copyLine();','copyLine();'), []);
  assert.deepEqual(await edit('这是手工输入的注释','//这是手工输入的注释'), []);
  assert.deepEqual(await edit('x', 'data.x'), []);
});
test('undo/redo is not a new AI snapshot', async () => {
  assert.deepEqual(await edit('','','',1), [[1,1,'','undo']]);
  assert.deepEqual(await edit('x','x','',2), [[1,1,'x','redo']]);
});
test('undo excludes identical exposed neighbors, redo restores just the inserted row', async () => {
  const line = 'write_log();';
  const both = `${line}\n${line}`;
  const len = line.length;
  assert.deepEqual(await edit('', line, '', 1, [0,0], [1,0]), [[1,1,'','undo']]);
  assert.deepEqual(await edit(line+'\r\n', both, '', 2), [[1,1,line,'redo']]);
  assert.deepEqual(await edit('', line, '', 1, [0,len], [1,len]), [[2,2,'','undo']]);
  assert.deepEqual(await edit('\n'+line, both, '', 2, [0,len]), [[2,2,line,'redo']]);
  assert.deepEqual(await edit('', line, '', 1, [0,5], [0,8]), [[1,1,line,'undo']]);
});
test('multiple hunks use original undo positions and post-edit redo positions', async () => {
  await change({reason: 1, document: doc('before\nafter'), contentChanges: [
    hunk('', [2,0], [3,0]), hunk('', [0,0], [1,0])
  ]});
  assert.deepEqual(await flush(), [[1,1,'','undo'],[3,3,'','undo']]);
  await change({reason: 2, document: doc('first();\nbefore\nsecond();\nafter'), contentChanges: [
    hunk('second();\n', [1,0]), hunk('first();\n')
  ]});
  assert.deepEqual(await flush(), [[1,1,'first();','redo'],[3,3,'second();','redo']]);
});
test('save filters formatter replacements, not immediate Tab or NES', async () => {
  clipboard = '';
  const original = 'const answer=42';
  const saved = 'const answer = 42';
  const formatted = saved+';';
  willSave({document: doc(original)});
  await change({document: doc(saved), contentChanges: [hunk(saved,[0,0],[0,original.length])]});
  didSave(doc(saved));
  await change({document: doc(formatted), contentChanges: [hunk(formatted,[0,0],[0,saved.length])]});
  await change({document: doc(formatted+'\nwrite_log();'), contentChanges: [hunk('\nwrite_log();',[0,formatted.length])]});
  const nes = 'const answer = compute();';
  await change({document: doc(nes+'\nwrite_log();'), contentChanges: [hunk(nes,[0,0],[0,formatted.length])]});
  assert.deepEqual(await flush(), [[2,2,'write_log();','completion'],[1,1,nes,'completion']]);
});
test('post-save whitespace outside literals is formatting, inside literals is a real replacement', async () => {
  const original = 'log("a b",42);';
  const formatted = 'log("a b", 42);';
  const replacement = 'log("ab", 42);';
  didSave(doc(original));
  change({document: doc(formatted), contentChanges: [hunk(formatted,[0,0],[0,original.length])]});
  change({document: doc(replacement), contentChanges: [hunk(replacement,[0,0],[0,formatted.length])]});
  assert.deepEqual(await flush(), [[1,1,replacement,'completion']]);
});
test('clipboard reads resolving in reverse preserve completion, completion, undo order', async () => {
  let release;
  clipboard = new Promise(resolve => { release = resolve; });
  change({document: doc('first();'), contentChanges: [hunk('first();')]});
  clipboard = '';
  change({document: doc('second();'), contentChanges: [hunk('second();',[0,0],[0,8])]});
  change({reason: 1, document: doc('first();'), contentChanges: [hunk('first();',[0,0],[0,9])]});
  release('');
  assert.deepEqual(await flush(), [[1,1,'first();','completion'],[1,1,'second();','completion'],[1,1,'first();','undo']]);
});
test('slow clipboard cannot put an earlier completion behind Undo, even across flushes', async () => {
  let release;
  clipboard = new Promise(resolve => { release = resolve; });
  const line = 'write_log();';
  const mutableDoc = doc(line);
  const accepted = change({document: mutableDoc, contentChanges: [hunk(line)]});
  mutableDoc.lineAt = () => ({text: 'later text'});
  const first = extension.deactivate();
  await change({reason: 1, document: doc(''), contentChanges: [hunk('',[0,0],[0,line.length])]});
  const second = extension.deactivate();
  release('');
  await Promise.all([accepted, first, second]);
  assert.deepEqual(await flush(), [[1,1,line,'completion'],[1,1,'','undo']]);
});
test('headless Remote SSH paste of nearby AI block or selected text + formatOnPaste is ignored, while short idiom Tab completion still works', async () => {
  clipboard = ''; // Simulate headless Linux Remote SSH where vscode.env.clipboard returns empty!
  const fnBlock = 'VOID fpath_test_log_print()\n{\n  NIO_FLOG_MD_ERROR("hello fpath!\\n");\n  return;\n}';
  // 1. Pasting an existing multi-line AI block right below (or above) with empty clipboard -> 0 completions
  const fullWithPasteBelow = fnBlock + '\n\n' + fnBlock;
  assert.deepEqual(await edit('\n\n' + fnBlock, fullWithPasteBelow, '', undefined, [4, 1], [4, 1]), []);

  // 2. Selecting a single line in editor, then pasting it nearby with empty clipboard + formatOnPaste follow-up -> 0 completions
  const singleLine = 'NIO_FLOG_MD_ERROR("custom selected line\\n");';
  selectionChange({
    selections: [{isEmpty: false}],
    textEditor: {document: {getText: () => singleLine}}
  });
  const unformatted = '  ' + singleLine.replace(', ', ',');
  await change({document: doc(unformatted), contentChanges: [hunk(unformatted)]});
  // Immediate formatOnPaste adds space after comma within 800ms window
  const formatted = '    ' + singleLine;
  await change({document: doc(formatted), contentChanges: [hunk(formatted, [0, 0], [0, unformatted.length])]});
  assert.deepEqual(await flush(), []);

  // 3. Shift+Alt+Down single-line duplication of adjacent 20+ char line -> 0 completions
  const stmt = 'const result = computeTotalValue(items);';
  assert.deepEqual(await edit('\n' + stmt, stmt + '\n' + stmt, '', undefined, [0, stmt.length], [0, stmt.length]), []);

  // 4. Genuine short 2-line error-handling Tab completion still counts even if identical idiom exists earlier in file!
  const idiom = 'if (err != nil) {\n  return err\n}';
  assert.deepEqual(await edit('\n' + idiom, idiom + '\nwork();\n' + idiom, '', undefined, [3, 7], [3, 7]),
    [[5, 7, idiom, 'completion']]);
});
test('cross-file selection does not suppress completion when OS clipboard differs; delayed paste + formatOnPaste stays ignored; upward completion emits line shift', async () => {
  // #6A: Selecting identical code in another file without copying (OS clipboard holds unrelated text) must NOT block completion
  const shared = 'sharedCall(alpha, beta);';
  selectionChange({
    selections: [{isEmpty: false}],
    textEditor: {document: {getText: () => shared}}
  });
  assert.deepEqual(await edit(shared, shared, 'unrelated_os_clipboard_content'), [[1, 1, shared, 'completion']]);

  // #6B: Slow async clipboard read resolving AFTER immediate formatOnPaste must still suppress both paste and formatter edit
  let releaseClip;
  clipboard = new Promise(resolve => { releaseClip = resolve; });
  const rawPaste = 'log(x,y,z)';
  const fmtPaste = 'log(x, y, z);';
  const p1 = change({document: doc(rawPaste), contentChanges: [hunk(rawPaste)]});
  const p2 = change({document: doc(fmtPaste), contentChanges: [hunk(fmtPaste, [0, 0], [0, rawPaste.length])]});
  setTimeout(() => releaseClip(rawPaste), 15);
  await Promise.all([p1, p2]);
  assert.deepEqual(await flush(), []);

  // #5: Upward multi-line completion insertion reports shift_from_line and line_delta so prior snapshots below shift down
  clipboard = '';
  const orig = 'calculateOriginalResult();';
  const ins = 'int new_line_above = 1;\nint another_insert = 2;\n';
  await change({document: doc(ins + orig), contentChanges: [hunk(ins, [0, 0], [0, 0])]});
  await extension.deactivate();
  const rawEvents = sent.splice(0);
  assert.equal(rawEvents.length, 1);
  assert.equal(rawEvents[0].start_line, 1);
  assert.equal(rawEvents[0].end_line, 2);
  assert.equal(rawEvents[0].shift_from_line, 1);
  assert.equal(rawEvents[0].line_delta, 2);
});
test('multi-hunk undo tags shared revision_group; save flushes immediately; single-key typing skips getText()', async () => {
  // #9: Multi-hunk Undo shares one revision_group, while a separate Undo gets a new revision_group
  await change({reason: 1, document: doc('before\nafter'), contentChanges: [
    hunk('', [2, 0], [3, 0]), hunk('', [0, 0], [1, 0])
  ]});
  await change({reason: 1, document: doc('after'), contentChanges: [
    hunk('', [0, 0], [1, 0])
  ]});
  await extension.deactivate();
  const revEvents = sent.splice(0);
  assert.equal(revEvents.length, 3);
  assert.equal(revEvents[0].revision_group, revEvents[1].revision_group);
  assert.notEqual(revEvents[1].revision_group, revEvents[2].revision_group);

  // #14: Saving document immediately flushes pending completion before git commit can run
  clipboard = '';
  const d = doc('autoCompleteCall();');
  await change({document: d, contentChanges: [hunk('autoCompleteCall();')]});
  willSave({document: d});
  await new Promise(r => setTimeout(r, 10));
  const flushedOnSave = sent.splice(0);
  assert.equal(flushedOnSave.length, 1);
  assert.equal(flushedOnSave[0].text, 'autoCompleteCall();');
  await extension.deactivate(); // clear save timers

  // #17: Single-character typing outside save window never materializes full document via getText()
  let getTextCalls = 0;
  const bigDoc = {
    uri: {scheme: 'file', fsPath: '/big.c', toString: () => 'file:///big.c'},
    lineCount: 5000,
    lineAt: () => ({text: 'int x;'}),
    getText: () => { getTextCalls++; return 'int x;'; }
  };
  await change({document: bigDoc, contentChanges: [hunk('x', [0, 4], [0, 4])]});
  assert.equal(getTextCalls, 0);
});

test('strict mode rejects ordinary snippet expansion and default mode marks inference', async () => {
  const text = 'userInput.trim()';
  const full = 'const value = ' + text;
  infer = false;
  try {
    assert.deepEqual(await edit(text, full, '', undefined, [0, 14]), []);
  } finally { infer = true; }
  await change({document: doc(full), contentChanges: [hunk(text, [0, 14])]});
  await extension.deactivate();
  assert.equal(sent.splice(0)[0].inferred, true);
});
