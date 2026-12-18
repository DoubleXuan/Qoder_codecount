export interface PluginConfig {
  /** Enable or disable attribution reporting (default: true). */
  enabled?: boolean;
  /** Path to the qoder-codecount binary (default: "qoder-codecount"). */
  cliPath?: string;
  /** Prefix added to tool_name for dashboard/log distinction (default: "dsh:"). Set "" to disable. */
  toolPrefix?: string;
  /** Timeout in milliseconds for each qoder-codecount hook invocation (default: 5000). */
  timeoutMs?: number;
  /** Emit diagnostic messages to stderr/logger when true (default: false). */
  debug?: boolean;
  /** Additional tool names to treat as read-only and skip in-process. */
  extraReadOnlyTools?: string[];
  /** Custom dispatcher override (primarily for unit tests). */
  dispatch?: HookDispatcher;
}

export type HookEventName = 'prompt-submit' | 'pre-tool' | 'post-tool' | 'stop';

export type HookDispatcher = (
  event: HookEventName,
  payload: Record<string, unknown>,
) => Promise<void>;

export interface CordisContext {
  on: (event: string, listener: (...args: any[]) => any) => (() => void) | void;
  logger?: (name: string) => {
    debug?: (...args: any[]) => void;
    warn?: (...args: any[]) => void;
    info?: (...args: any[]) => void;
  };
  baseDir?: string;
}

export declare const name: string;
export declare const reusable: boolean;
export declare function apply(ctx: CordisContext, config?: PluginConfig): void;
export declare function isReadOnlyTool(toolName: string, extraReadOnlyTools?: string[]): boolean;
export declare function formatToolName(rawName: string, prefix?: string): string;
export declare function stripToolPrefix(toolName: string, prefix?: string): string;
export declare function extractRawToolName(exec: unknown): string;
export declare function buildToolPayload(
  exec: unknown,
  result: unknown,
  opts?: { toolPrefix?: string; fallbackCwd?: string; extraReadOnlyTools?: string[] },
): Record<string, unknown>;
export declare function buildStepPayload(
  stepCtx: unknown,
  opts?: { toolPrefix?: string; fallbackCwd?: string },
): Record<string, unknown>;
