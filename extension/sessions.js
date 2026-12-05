'use strict';

const vscode = require('vscode');
const fs = require('node:fs/promises');
const path = require('node:path');

class Sessions {
  constructor(context) {
    this.terminals = new Map();
    context.subscriptions.push(vscode.window.onDidCloseTerminal(terminal => {
      for (const [key, value] of this.terminals) {
        if (value === terminal) this.terminals.delete(key);
      }
    }));
  }

  async open(session, runtime, options = {}) {
    if (!session?.id) return false;
    const insideProject = session.cwd && vscode.workspace.workspaceFolders?.some(folder => {
      const relative = path.relative(folder.uri.fsPath, session.cwd);
      return relative === '' || (!relative.startsWith(`..${path.sep}`) && relative !== '..' && !path.isAbsolute(relative));
    });
    if (session.agent === 'codex') {
      if (session.owned) {
        return this.terminal(session, runtime.codex, ['resume', '--remote', `unix://${runtime.codexSocket}`, session.id]);
      }
      if (session.launcher === 'codex-daemon' && runtime.codexDaemonSocket) {
        const endpoint = await fs.realpath(runtime.codexDaemonSocket).catch(() => null);
        if (endpoint && await fs.stat(endpoint).then(info => info.isSocket(), () => false)) {
          return this.terminal(session, runtime.codex, ['resume', '--remote', `unix://${endpoint}`, session.id]);
        }
      }
      if (!options.terminal && session.launcher === 'codex-vscode' && vscode.extensions.getExtension('openai.chatgpt')) {
        const uri = vscode.Uri.parse(`${vscode.env.uriScheme}://openai.chatgpt/local/${encodeURIComponent(session.id)}`);
        if (await vscode.env.openExternal(await vscode.env.asExternalUri(uri))) return true;
      }
      if (!options.terminal && session.launcher === 'codex-desktop') {
        const uri = vscode.Uri.parse(`codex://threads/${encodeURIComponent(session.id)}`);
        if (await vscode.env.openExternal(uri)) return true;
      }
      // Commencing a second client for an outside live Codex CLI thread can contend with the original.
      if (session.status === 'active' || session.status === 'waiting') return false;
      if (options.terminal || ['done', 'failed', 'idle'].includes(session.status)) {
        return this.terminal(session, runtime.codex, ['resume', session.id]);
      }
      return false;
    }
    if (session.agent === 'claude') {
      if (session.launcher === 'claude-new') {
        return this.terminal(session, runtime.claude, ['--session-id', session.id, '--permission-mode', 'manual']);
      }
      if (session.launcher === 'claude-background' && (session.managed || ['active', 'waiting'].includes(session.status))) {
        const jobId = session.token || session.id;
        return this.terminal({ ...session, id: jobId }, runtime.claude, ['attach', jobId]);
      }
      if (!options.terminal && insideProject && vscode.extensions.getExtension('anthropic.claude-code')) {
        const uri = `${vscode.env.uriScheme}://anthropic.claude-code/open?session=${encodeURIComponent(session.id)}`;
        return vscode.env.openExternal(vscode.Uri.parse(uri));
      }
      if (session.launcher === 'claude-interactive' && ['active', 'waiting'].includes(session.status)) return false;
      return this.terminal(session, runtime.claude, ['--resume', session.id, '--permission-mode', 'manual']);
    }
    return false;
  }

  trust(run, runtime) {
    return this.terminal({ agent: 'claude', id: `trust:${run.id}`, cwd: run.worktree, title: 'Claude Code workspace trust' },
      runtime.claude, ['--permission-mode', 'manual']);
  }

  terminal(session, shellPath, shellArgs) {
    const key = `${session.agent}:${session.id}`;
    let terminal = this.terminals.get(key);
    if (!terminal) {
      const env = session.agent === 'claude' ? {
        ANTHROPIC_API_KEY: null, ANTHROPIC_AUTH_TOKEN: null, ANTHROPIC_BASE_URL: null, CLAUDE_CODE_OAUTH_TOKEN: null,
        CLAUDE_CODE_USE_BEDROCK: null, CLAUDE_CODE_USE_VERTEX: null, CLAUDE_CODE_USE_FOUNDRY: null, CLAUDECODE: null
      } : { OPENAI_API_KEY: null, CODEX_API_KEY: null, OPENAI_BASE_URL: null };
      terminal = vscode.window.createTerminal({
        name: session.title || (session.agent === 'codex' ? 'Codex' : 'Claude Code'), shellPath, shellArgs,
        cwd: session.cwd || undefined, env, location: { viewColumn: vscode.ViewColumn.Beside, preserveFocus: false }
      });
      this.terminals.set(key, terminal);
    }
    terminal.show();
    return true;
  }
}

module.exports = { Sessions };
