'use strict';

const DEFAULT_READ_ONLY_TOOLS = new Set([
  'read',
  'read_file',
  'readfile',
  'view_file',
  'view_file_outline',
  'view_code_item',
  'cat',
  'grep',
  'grep_search',
  'ripgrep',
  'rg',
  'glob',
  'find',
  'find_by_name',
  'find_files',
  'ls',
  'list_dir',
  'list_files',
  'listdir',
  'search',
  'codebase_search',
  'semantic_search',
  'web_search',
  'websearch',
  'web_fetch',
  'webfetch',
  'fetch',
  'read_url_content',
  'todowrite',
  'todoread',
  'todo_write',
  'todo_read',
  'task',
  'ask_user_question',
  'askuserquestion',
  'think',
  'plan',
]);

function asRecord(val) {
  if (val && typeof val === 'object' && !Array.isArray(val)) {
    return val;
  }
  return undefined;
}

function parseMaybeJSON(val) {
  if (typeof val === 'string') {
    const trimmed = val.trim();
    if (trimmed.startsWith('{') && trimmed.endsWith('}')) {
      try {
        return asRecord(JSON.parse(trimmed));
      } catch {
        return undefined;
      }
    }
    return undefined;
  }
  return asRecord(val);
}

function firstString(obj, keys) {
  if (!obj) {
    return '';
  }
  for (const key of keys) {
    const v = obj[key];
    if (typeof v === 'string' && v.trim() !== '') {
      return v.trim();
    }
  }
  return '';
}

function normalizePath(p) {
  const trimmed = p.trim();
  return trimmed.startsWith('file://') ? trimmed.slice('file://'.length) : trimmed;
}

function stripToolPrefix(toolName, prefix = 'dsh:') {
  const trimmed = String(toolName || '').trim();
  if (!trimmed) {
    return '';
  }
  const lower = trimmed.toLowerCase();
  const pLower = String(prefix || '').toLowerCase();
  if (pLower && lower.startsWith(pLower)) {
    return trimmed.slice(prefix.length).trim();
  }
  if (lower.startsWith('dsh:')) {
    return trimmed.slice(4).trim();
  }
  return trimmed;
}

function isReadOnlyTool(toolName, extraReadOnlyTools) {
  const base = stripToolPrefix(toolName).toLowerCase();
  if (!base) {
    return false;
  }
  if (DEFAULT_READ_ONLY_TOOLS.has(base)) {
    return true;
  }
  if (Array.isArray(extraReadOnlyTools) && extraReadOnlyTools.length > 0) {
    for (const extra of extraReadOnlyTools) {
      if (stripToolPrefix(extra).toLowerCase() === base) {
        return true;
      }
    }
  }
  return false;
}

function formatToolName(rawName, prefix = 'dsh:') {
  const clean = String(rawName || '').trim();
  if (!clean) {
    return prefix ? `${prefix}agent` : 'Agent';
  }
  if (!prefix) {
    return clean;
  }
  if (clean.toLowerCase().startsWith(prefix.toLowerCase())) {
    return clean;
  }
  return `${prefix}${clean}`;
}

function extractRawToolName(exec) {
  const rec = asRecord(exec);
  if (!rec) {
    return '';
  }
  const direct = firstString(rec, ['toolName', 'tool_name', 'name']);
  if (direct) {
    return direct;
  }
  const toolObj = asRecord(rec.tool);
  if (toolObj) {
    const nested = firstString(toolObj, ['name', 'id', 'toolName']);
    if (nested) {
      return nested;
    }
  }
  const callObj = asRecord(rec.call) || asRecord(rec.toolCall);
  if (callObj) {
    const nested = firstString(callObj, ['name', 'toolName', 'tool_name']);
    if (nested) {
      return nested;
    }
  }
  return firstString(rec, ['tool']);
}

function extractToolInput(exec) {
  for (const key of ['args', 'input', 'arguments', 'toolInput', 'tool_input', 'params']) {
    const parsed = parseMaybeJSON(exec[key]);
    if (parsed) {
      return parsed;
    }
  }
  const callObj = asRecord(exec.call) || asRecord(exec.toolCall);
  if (callObj) {
    for (const key of ['args', 'input', 'arguments', 'params']) {
      const parsed = parseMaybeJSON(callObj[key]);
      if (parsed) {
        return parsed;
      }
    }
  }
  return undefined;
}

function extractSessionID(obj) {
  if (!obj) {
    return '';
  }
  const direct = firstString(obj, [
    'sessionId',
    'session_id',
    'conversationId',
    'conversation_id',
    'threadId',
    'thread_id',
  ]);
  if (direct) {
    return direct;
  }
  const id = firstString(obj.agent?.session?.header, ['id']);
  if (id) return id;
  const session = asRecord(obj.session) || asRecord(obj.agent) || asRecord(obj.context);
  return firstString(session, ['id', 'sessionId', 'session_id']);
}

function extractCallID(obj) {
  if (!obj) {
    return '';
  }
  const direct = firstString(obj, [
    'callId',
    'call_id',
    'toolCallId',
    'tool_call_id',
    'toolUseId',
    'tool_use_id',
    'id',
  ]);
  if (direct) {
    return direct;
  }
  const callObj = asRecord(obj.call) || asRecord(obj.toolCall);
  return firstString(callObj, ['id', 'callId', 'toolCallId']);
}

function extractModelName(obj) {
  if (!obj) {
    return '';
  }
  const direct = firstString(obj, ['model', 'modelName', 'model_name']);
  if (direct) {
    return direct;
  }
  const modelObj = asRecord(obj.model);
  if (modelObj) {
    const nested = firstString(modelObj, ['id', 'name', 'model']);
    if (nested) {
      return nested;
    }
  }
  const session = asRecord(obj.session) || asRecord(obj.agent);
  return firstString(session, ['model', 'modelName', 'model_name']);
}

function extractCWD(obj, input, fallbackCwd) {
  const keys = [
    'cwd',
    'workDir',
    'workdir',
    'workingDirectory',
    'working_directory',
    'workspace',
    'workspaceDir',
    'projectDir',
    'project_dir',
  ];
  const fromObj = firstString(obj, keys);
  if (fromObj) {
    return fromObj;
  }
  const workspace = firstString(obj?.agent?.session?.header, ['cwd']);
  if (workspace) return workspace;
  const fromInput = firstString(input, keys);
  if (fromInput) {
    return fromInput;
  }
  const session = asRecord(obj && obj.session) || asRecord(obj && obj.context) || asRecord(obj && obj.env);
  const fromSession = firstString(session, keys);
  if (fromSession) {
    return fromSession;
  }
  return fallbackCwd || process.cwd();
}

function extractCommand(obj, input) {
  const keys = ['command', 'cmd', 'commandLine', 'command_line', 'script'];
  return firstString(input, keys) || firstString(obj, keys);
}

function extractSingleEdit(rec) {
  const oldStr =
    typeof rec.old_string === 'string'
      ? rec.old_string
      : typeof rec.oldString === 'string'
        ? rec.oldString
        : typeof rec.old_text === 'string'
          ? rec.old_text
          : typeof rec.search === 'string'
            ? rec.search
            : undefined;
  const newStr =
    typeof rec.new_string === 'string'
      ? rec.new_string
      : typeof rec.newString === 'string'
        ? rec.newString
        : typeof rec.new_text === 'string'
          ? rec.new_text
          : typeof rec.replace === 'string'
            ? rec.replace
            : undefined;
  if (oldStr === undefined && newStr === undefined) {
    return undefined;
  }
  const fp = firstString(rec, ['file_path', 'filePath', 'path', 'target_file', 'targetFile']);
  const edit = {};
  if (fp) {
    edit.file_path = normalizePath(fp);
  }
  if (oldStr !== undefined) {
    edit.old_string = oldStr;
  }
  if (newStr !== undefined) {
    edit.new_string = newStr;
  }
  return edit;
}

function extractFilePathsAndEdits(sources) {
  const seen = new Set();
  const filePaths = [];
  const edits = [];

  const addPath = (p) => {
    const clean = normalizePath(p);
    if (clean && !seen.has(clean)) {
      seen.add(clean);
      filePaths.push(clean);
    }
  };

  const pathKeys = [
    'file_path',
    'filePath',
    'filepath',
    'path',
    'target_file',
    'targetFile',
    'absolute_path',
    'absolutePath',
    'filename',
    'file',
    'uri',
  ];

  for (const src of sources) {
    if (!src) {
      continue;
    }
    const topEdit = extractSingleEdit(src);
    if (topEdit) {
      edits.push(topEdit);
    }
    for (const k of pathKeys) {
      const v = src[k];
      if (typeof v === 'string' && v.trim() !== '') {
        addPath(v);
      }
    }
    for (const arrKey of ['files', 'paths', 'edits']) {
      const arr = src[arrKey];
      if (!Array.isArray(arr)) {
        continue;
      }
      for (const item of arr) {
        if (typeof item === 'string') {
          addPath(item);
        } else {
          const itemRec = asRecord(item);
          if (!itemRec) {
            continue;
          }
          const subEdit = extractSingleEdit(itemRec);
          if (subEdit) {
            edits.push(subEdit);
          }
          for (const k of ['file_path', 'filePath', 'path', 'target_file']) {
            const v = itemRec[k];
            if (typeof v === 'string' && v.trim() !== '') {
              addPath(v);
            }
          }
        }
      }
    }
  }

  return { filePaths, edits };
}

function extractWrittenPaths(sources) {
  const out = [];
  let foundKey = false;
  for (const src of sources) {
    if (!src) {
      continue;
    }
    for (const key of [
      'written_files',
      'writtenFiles',
      'edited_files',
      'editedFiles',
      'modified_files',
      'modifiedFiles',
      'changed_files',
      'changedFiles',
    ]) {
      const arr = src[key];
      if (!Array.isArray(arr)) {
        continue;
      }
      foundKey = true;
      for (const item of arr) {
        if (typeof item === 'string' && item.trim() !== '') {
          out.push(normalizePath(item));
        } else {
          const rec = asRecord(item);
          const p = firstString(rec, ['file_path', 'filePath', 'path']);
          if (p) {
            out.push(normalizePath(p));
          }
        }
      }
    }
  }
  return foundKey ? out : undefined;
}

function extractFailed(result) {
  const rec = asRecord(result);
  if (!rec) {
    return false;
  }
  if (rec.isError === true || rec.is_error === true || rec.error === true) {
    return true;
  }
  if (typeof rec.error === 'string' && rec.error.trim() !== '') {
    return true;
  }
  if (rec.success === false || rec.ok === false) {
    return true;
  }
  if (typeof rec.status === 'string' && rec.status.toLowerCase() === 'failed') {
    return true;
  }
  return false;
}

function buildToolPayload(exec, result, opts = {}) {
  const execRec = asRecord(exec) || {};
  const resultRec = asRecord(result);
  const input = extractToolInput(execRec);
  const rawName = extractRawToolName(execRec);
  const toolPrefix = opts.toolPrefix !== undefined ? opts.toolPrefix : 'dsh:';

  const payload = {
    tool_name: formatToolName(rawName, toolPrefix),
    cwd: extractCWD(execRec, input, opts.fallbackCwd),
  };

  const callId = extractCallID(execRec);
  if (callId) {
    payload.tool_call_id = callId;
  }
  const sessionId = extractSessionID(execRec);
  if (sessionId) {
    payload.session_id = sessionId;
  }
  const model = extractModelName(execRec);
  if (model) {
    payload.model_name = model;
  }

  const command = extractCommand(execRec, input);
  if (command) {
    payload.command = command;
  }

  const { filePaths, edits } = extractFilePathsAndEdits([input, execRec]);
  const toolInputOut = {};
  if (command) {
    toolInputOut.command = command;
  }
  if (filePaths.length === 1) {
    toolInputOut.file_path = filePaths[0];
  } else if (filePaths.length > 1) {
    toolInputOut.files = filePaths;
  }
  if (edits.length > 0) {
    toolInputOut.edits = edits;
  }
  if (Object.keys(toolInputOut).length > 0) {
    payload.tool_input = toolInputOut;
  }

  if (result !== undefined) {
    const toolResultOut = {};
    if (extractFailed(resultRec)) {
      toolResultOut.is_error = true;
    }
    const written = extractWrittenPaths([
      resultRec,
      asRecord(resultRec && resultRec.metadata),
      asRecord(resultRec && resultRec.data),
    ]);
    if (written !== undefined) {
      toolResultOut.written_files = written;
    }
    if (Object.keys(toolResultOut).length > 0) {
      payload.tool_result = toolResultOut;
    }
  }

  return payload;
}

function buildStepPayload(stepCtx, opts = {}) {
  const rec = asRecord(stepCtx) || {};
  const payload = {
    cwd: extractCWD(rec, undefined, opts.fallbackCwd),
  };
  const sessionId = extractSessionID(rec);
  if (sessionId) {
    payload.session_id = sessionId;
  }
  const model = extractModelName(rec);
  if (model) {
    payload.model_name = model;
  }
  const written = extractWrittenPaths([
    rec,
    asRecord(rec.result),
    asRecord(rec.metadata),
  ]);
  if (written !== undefined) {
    payload.written_files = written;
  }
  return payload;
}

module.exports = {
  buildStepPayload,
  buildToolPayload,
  extractRawToolName,
  formatToolName,
  isReadOnlyTool,
  stripToolPrefix,
};
