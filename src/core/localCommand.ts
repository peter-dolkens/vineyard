/**
 * Slash commands as Claude Code writes them into a transcript. One it runs itself (/model, /effort,
 * /compact) is a caveat line for the model, a line naming the command, and a line with what it printed;
 * a skill or custom command is the naming line alone, and starts a turn. None of it is text a person
 * typed, so the chat takes it apart instead of showing the tags.
 */

export interface CommandText {
  /** With its slash: "/model". */
  name?: string;
  args?: string;
  /** What the command printed; empty when it printed nothing. */
  output?: string;
  /** The output is an error's. */
  failed?: boolean;
  /** The note telling the model the command was the user's own, which comes before one Claude Code ran. */
  caveat: boolean;
  /** Anything beside the tags. */
  rest: string;
}

const STARTS = /^\s*<(?:command-(?:name|message|args)|local-command-(?:caveat|stdout|stderr))>/;
const TAG = /<(command-name|command-message|command-args|local-command-caveat|local-command-stdout|local-command-stderr)>([\s\S]*?)<\/\1>/g;
// eslint-disable-next-line no-control-regex
const ANSI = /\x1b\[[0-9;?]*[A-Za-z]/g;

export function parseCommandText(text: string): CommandText | undefined {
  if (!STARTS.test(text)) return undefined;
  const c: CommandText = { caveat: false, rest: '' };
  let found = false;
  const rest = text.replace(TAG, (_, tag: string, inner: string) => {
    found = true;
    const v = inner.replace(ANSI, '').trim();
    if (tag === 'command-name') c.name = v.startsWith('/') ? v : `/${v}`;
    else if (tag === 'command-args') c.args = v || undefined;
    else if (tag === 'local-command-caveat') c.caveat = true;
    else if (tag === 'local-command-stdout' || tag === 'local-command-stderr') {
      c.output = [c.output, v].filter(Boolean).join('\n');
      if (tag === 'local-command-stderr' && v) c.failed = true;
    }
    return '';
  });
  if (!found) {
    // Cut short in a list: the name, if it got that far, is still worth showing.
    const name = /<command-name>\s*(\/?[\w:.-]+)/.exec(text)?.[1] ?? /<command-message>\s*([\w:.-]+)/.exec(text)?.[1];
    if (!name) return undefined;
    return { name: name.startsWith('/') ? name : `/${name}`, caveat: false, rest: '' };
  }
  c.rest = rest.trim();
  return c;
}

/** Commands that change how the session runs, and what each changes. */
const SETTING: Record<string, { label: string; icon: string }> = {
  '/model': { label: 'Model', icon: 'chip' },
  '/effort': { label: 'Effort', icon: 'dashboard' },
  '/fast': { label: 'Fast mode', icon: 'zap' },
};

export function settingCommand(name: string | undefined): { label: string; icon: string } | undefined {
  return name && Object.hasOwn(SETTING, name) ? SETTING[name] : undefined;
}

/** The command as it was typed: "/model opus". */
export function commandLine(c: CommandText): string {
  return [c.name, c.args].filter(Boolean).join(' ');
}
