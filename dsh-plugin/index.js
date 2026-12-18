'use strict';

const {
  buildStepPayload,
  buildToolPayload,
  extractRawToolName,
  formatToolName,
  isReadOnlyTool,
  stripToolPrefix,
} = require('./lib/extract');
const { createCliDispatcher } = require('./lib/runner');

const name = 'qoder-codecount-dsh';
const reusable = false;

/**
 * Cordis plugin entry point for DeepSeek Harness (dsh).
 *
 * Mounts read-only observers onto DSH lifecycle events and forwards
 * normalized file-edit / shell tool snapshots to `qoder-codecount hook`.
 * Never vetoes, alters, or blocks agent steps or tool executions.
 */
function apply(ctx, config = {}) {
  if (config && config.enabled === false) {
    return;
  }

  const cliPath = (config && config.cliPath && String(config.cliPath).trim()) || 'qoder-codecount';
  const toolPrefix = config && config.toolPrefix !== undefined ? String(config.toolPrefix) : 'dsh:';
  const timeoutMs = (config && typeof config.timeoutMs === 'number') ? config.timeoutMs : 5000;
  const debug = Boolean(config && config.debug);
  const extraReadOnlyTools = config && config.extraReadOnlyTools;
  const logger = ctx && typeof ctx.logger === 'function' ? ctx.logger(name) : undefined;

  const log = (msg) => {
    if (!debug) {
      return;
    }
    if (logger && typeof logger.debug === 'function') {
      logger.debug(msg);
    } else {
      process.stderr.write(`[${name}] ${msg}\n`);
    }
  };

  const dispatch =
    (config && typeof config.dispatch === 'function' && config.dispatch) ||
    createCliDispatcher({
      cliPath,
      timeoutMs,
      debug,
      log,
    });

  const extractOpts = {
    toolPrefix,
    extraReadOnlyTools,
  };

  // Track active session baselines so we only capture prompt-submit once per
  // turn when agent/pre-step fires across multiple tool-calling iterations.
  const activeTurns = new Set();

  const safeDispatch = async (event, payload) => {
    try {
      await dispatch(event, payload);
    } catch (err) {
      log(`dispatch ${event} error: ${String(err)}`);
    }
  };

  // 1. agent/pre-step (waterfall): capture turn baseline once before the first step of a turn.
  ctx.on('agent/pre-step', async (...args) => {
    const next = typeof args[args.length - 1] === 'function' ? args[args.length - 1] : undefined;
    const stepCtx = args[0];
    const payload = buildStepPayload(stepCtx, extractOpts);
    const turnKey = String(payload.session_id || payload.cwd || '__default__');

    if (!activeTurns.has(turnKey)) {
      activeTurns.add(turnKey);
      await safeDispatch('prompt-submit', payload);
    }

    return next ? next() : undefined;
  });

  // 2. tools/pre-execute (waterfall): snapshot file/worktree before mutating tool runs.
  ctx.on('tools/pre-execute', async (...args) => {
    const next = typeof args[args.length - 1] === 'function' ? args[args.length - 1] : undefined;
    const exec = args[0];
    const rawTool = extractRawToolName(exec);

    // Fast in-process skip for read-only tools: avoids spawning a subprocess altogether.
    if (!isReadOnlyTool(rawTool, extraReadOnlyTools)) {
      const payload = buildToolPayload(exec, undefined, extractOpts);
      await safeDispatch('pre-tool', payload);
    }

    return next ? next() : undefined;
  });

  // 3. tools/post-execute (waterfall): record added AI lines after mutating tool finishes.
  // Supports both `(exec, result, next)` and `(eventObj, next)` Cordis signatures.
  ctx.on('tools/post-execute', async (...args) => {
    const next = typeof args[args.length - 1] === 'function' ? args[args.length - 1] : undefined;
    const exec = args[0];
    const resultArg =
      args.length >= 3 || (!next && args.length >= 2)
        ? args[1]
        : exec && exec.result;
    const rawTool = extractRawToolName(exec);

    // Let downstream post-execute middleware run and preserve its return value.
    const nextResult = next ? await next() : resultArg;

    if (!isReadOnlyTool(rawTool, extraReadOnlyTools)) {
      const effectiveResult = resultArg !== undefined ? resultArg : nextResult;
      const payload = buildToolPayload(exec, effectiveResult, extractOpts);
      await safeDispatch('post-tool', payload);
    }

    return nextResult;
  });

  // 4. agent/turn-stopping (serial/waterfall): finalize turn and release baseline guard.
  ctx.on('agent/turn-stopping', async (...args) => {
    const next = typeof args[args.length - 1] === 'function' ? args[args.length - 1] : undefined;
    const turnCtx = args[0];
    const payload = buildStepPayload(turnCtx, extractOpts);
    const turnKey = String(payload.session_id || payload.cwd || '__default__');

    activeTurns.delete(turnKey);
    await safeDispatch('stop', payload);

    return next ? next() : undefined;
  });
}

module.exports = {
  name,
  reusable,
  apply,
  default: { name, reusable, apply },
  buildStepPayload,
  buildToolPayload,
  createCliDispatcher,
  extractRawToolName,
  formatToolName,
  isReadOnlyTool,
  stripToolPrefix,
};
