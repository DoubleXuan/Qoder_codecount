'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

const plugin = require(path.join(__dirname, '..', 'dsh-plugin', 'index.js'));

function createMockCordis(baseDir = '/workspace/repo') {
  const listeners = new Map();
  return {
    baseDir,
    on(event, fn) {
      if (!listeners.has(event)) {
        listeners.set(event, []);
      }
      listeners.get(event).push(fn);
      return () => {
        const list = listeners.get(event) || [];
        const idx = list.indexOf(fn);
        if (idx >= 0) list.splice(idx, 1);
      };
    },
    async emitWaterfall(event, args, terminal) {
      const list = listeners.get(event) || [];
      let index = 0;
      const run = async () => {
        if (index < list.length) {
          const fn = list[index++];
          return fn(...args, run);
        }
        return terminal ? terminal() : undefined;
      };
      return run();
    },
  };
}

test('dsh-plugin: skips read-only tools in-process without dispatching', async () => {
  const ctx = createMockCordis();
  const dispatched = [];
  plugin.apply(ctx, {
    dispatch: async (event, payload) => {
      dispatched.push({ event, payload });
    },
  });

  const decision = await ctx.emitWaterfall(
    'tools/pre-execute',
    [{ toolName: 'read_file', callId: 'c1', args: { file_path: 'a.go' } }],
    async () => ({ kind: 'allow' }),
  );
  assert.deepEqual(decision, { kind: 'allow' });

  const postRes = await ctx.emitWaterfall(
    'tools/post-execute',
    [
      { toolName: 'grep', callId: 'c2', args: { pattern: 'foo' } },
      { content: 'matched' },
    ],
    async () => ({ content: 'matched' }),
  );
  assert.deepEqual(postRes, { content: 'matched' });
  assert.equal(dispatched.length, 0);
});

test('dsh-plugin: dispatches prompt-submit once per turn, pre-tool, post-tool, and stop', async () => {
  const ctx = createMockCordis('/repo');
  const dispatched = [];
  plugin.apply(ctx, {
    dispatch: async (event, payload) => {
      dispatched.push({ event, payload });
    },
  });

  // Two agent/pre-step iterations in the same turn -> only 1 prompt-submit
  await ctx.emitWaterfall('agent/pre-step', [{ sessionId: 's1', cwd: '/repo', model: 'deepseek-v4' }], async () => 'step1');
  await ctx.emitWaterfall('agent/pre-step', [{ sessionId: 's1', cwd: '/repo', model: 'deepseek-v4' }], async () => 'step2');

  // Mutating edit tool
  const exec = {
    toolName: 'edit_file',
    callId: 'call-42',
    sessionId: 's1',
    model: 'deepseek-v4',
    cwd: '/repo',
    args: {
      file_path: '/repo/main.go',
      old_string: 'return 1',
      new_string: 'return 2',
    },
  };
  const preDecision = await ctx.emitWaterfall('tools/pre-execute', [exec], async () => ({ kind: 'allow' }));
  assert.deepEqual(preDecision, { kind: 'allow' });

  const postOut = await ctx.emitWaterfall(
    'tools/post-execute',
    [exec, { success: true, written_files: ['/repo/main.go'] }],
    async () => ({ ok: true }),
  );
  assert.deepEqual(postOut, { ok: true });

  // Turn stopping resets baseline guard
  await ctx.emitWaterfall('agent/turn-stopping', [{ sessionId: 's1', cwd: '/repo' }], async () => 'stopped');

  // Next turn fires prompt-submit again
  await ctx.emitWaterfall('agent/pre-step', [{ sessionId: 's1', cwd: '/repo' }], async () => 'turn2');

  assert.deepEqual(
    dispatched.map((d) => d.event),
    ['prompt-submit', 'pre-tool', 'post-tool', 'stop', 'prompt-submit'],
  );

  const pre = dispatched[1].payload;
  assert.equal(pre.tool_name, 'dsh:edit_file');
  assert.equal(pre.tool_call_id, 'call-42');
  assert.equal(pre.session_id, 's1');
  assert.equal(pre.model_name, 'deepseek-v4');
  assert.equal(pre.tool_input.file_path, '/repo/main.go');
  assert.equal(pre.tool_input.edits.length, 1);
  assert.equal(pre.tool_input.edits[0].new_string, 'return 2');

  const post = dispatched[2].payload;
  assert.deepEqual(post.tool_result.written_files, ['/repo/main.go']);
});

test('dsh-plugin: extracts shell commands and tool failure flags accurately', async () => {
  const ctx = createMockCordis('/repo');
  const dispatched = [];
  plugin.apply(ctx, {
    dispatch: async (event, payload) => {
      dispatched.push({ event, payload });
    },
  });

  const exec = {
    name: 'bash',
    id: 'call-sh-1',
    session: { id: 'sess-9' },
    arguments: JSON.stringify({ command: 'echo hi > out.txt' }),
  };

  await ctx.emitWaterfall('tools/post-execute', [exec, { isError: true }], async () => ({ isError: true }));

  assert.equal(dispatched.length, 1);
  assert.equal(dispatched[0].payload.tool_name, 'dsh:bash');
  assert.equal(dispatched[0].payload.command, 'echo hi > out.txt');
  assert.equal(dispatched[0].payload.session_id, 'sess-9');
  assert.equal(dispatched[0].payload.tool_call_id, 'call-sh-1');
  assert.equal(dispatched[0].payload.tool_result.is_error, true);
});

test('dsh-plugin: fail-open when dispatcher throws so DSH execution is never blocked', async () => {
  const ctx = createMockCordis('/repo');
  plugin.apply(ctx, {
    dispatch: async () => {
      throw new Error('cli missing');
    },
  });

  const res = await ctx.emitWaterfall(
    'tools/pre-execute',
    [{ toolName: 'write_file', args: { file_path: 'x.ts' } }],
    async () => ({ kind: 'allow' }),
  );
  assert.deepEqual(res, { kind: 'allow' });
});

test('dsh-plugin: extracts agent.session.header.{id,cwd} and ignores profile ctx.baseDir', async () => {
  const ctx = createMockCordis('/home/user/.dsh/profiles/web');
  const dispatched = [];
  plugin.apply(ctx, {
    dispatch: async (event, payload) => {
      dispatched.push({ event, payload });
    },
  });

  // Real DSH nests session id and workspace cwd under agent.session.header
  await ctx.emitWaterfall(
    'agent/pre-step',
    [{ agent: { session: { header: { id: 'hdr-sess-1', cwd: '/work/real-repo' } } } }],
    async () => undefined,
  );
  // Event without explicit cwd should fall back to process.cwd(), NOT ctx.baseDir
  await ctx.emitWaterfall(
    'tools/pre-execute',
    [{ toolName: 'write_file', args: { file_path: 'foo.go' } }],
    async () => ({ kind: 'allow' }),
  );

  assert.equal(dispatched.length, 2);
  assert.equal(dispatched[0].payload.session_id, 'hdr-sess-1');
  assert.equal(dispatched[0].payload.cwd, '/work/real-repo');
  assert.equal(dispatched[1].payload.cwd, process.cwd());
  assert.notEqual(dispatched[1].payload.cwd, '/home/user/.dsh/profiles/web');
});
