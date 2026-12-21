"""NemoChonk's native control-token protocol. Never infer calls from decoded prose."""
import regex

from serve import nemochonk_dialect as dialect
from serve.frontend import Event, ToolCall
from serve.ncx_tool_schema import InvalidToolCall, ToolSchemas
from strata_control import nemochonk_family as nc

# Hold only a possible opener, never a growing argument string. Match the
# decoder's name alphabet and the dialect's alternative array envelope.
_GAP = rf'\s{{0,{dialect.MAX_GAP_CHARS}}}'
_NAME = rf'[A-Za-z0-9_.:-]{{1,{dialect.MAX_NAME_CHARS}}}'
_LITERAL = regex.compile(rf'\[TOOL_CALLS\]{_GAP}(?:{_NAME}{_GAP}\[ARGS\]|\[{_GAP}[{{])')
_QUOTE = ('"', "'", '“', '‘', '>')


class ToolReply:
    # Service's parser interface: thinking is a separate channel, not XML state.
    state = "content"
    rescued = refused = unread = 0
    wrap_up = dialect.WRAP_UP
    wrap_up_short = dialect.WRAP_UP_SHORT

    def __init__(self, schemas: ToolSchemas, tok, force=None, *, correcting=False):
        self.schemas = schemas
        self.tok = tok
        self.force = force
        self.required_name = force[len(dialect.CALLS):-len(dialect.ARGS)] if force and force.endswith(dialect.ARGS) else None
        self.correcting = correcting
        self.reasoning_now = False
        self.in_call = False
        self.invalid = False
        self.name = None
        self.body = bytearray()
        self.calls = []
        self.pending = ''
        self.literal = False
        self.has_prose = False
        self.in_code = False
        self.quoted = False

    @property
    def clean(self):
        return not (self.in_call or self.pending or self.invalid)

    @property
    def mode(self):
        # GEN/BGEN after a forced prefix starts inside the name or arguments.
        return 3 if self.name is not None else 2 if self.in_call else 1

    def prime(self):
        self.in_call = True
        self.name = self.required_name

    def _content(self, piece):
        text = self.pending + piece
        self.pending = ''
        if '[' in text:
            # Partial matches survive arbitrary BPE boundaries. Once the
            # header matches, suppress the entire remaining attempt.
            match = _LITERAL.search(text, partial=True)
            if match and match.start() < len(text):
                prefix = text[:match.start()]
                if match.partial:
                    self.pending = text[match.start():]
                    text = prefix
                elif not self._example(prefix):
                    self.literal = self.invalid = True
                    text = prefix
        if not text:
            return []
        if '`' in text:
            self.in_code ^= bool(text.count('`') % 2)
        if text.strip():
            self.has_prose = True
            self.quoted = text.rstrip().endswith(_QUOTE)
        return [Event('content', text)]

    def _example(self, prefix):
        if self.in_code ^ bool(prefix.count('`') % 2):
            return True
        return prefix.rstrip().endswith(_QUOTE) if prefix.strip() else self.quoted

    def feed_token(self, piece, token):
        if self.invalid:
            return []
        if not self.reasoning_now and not self.in_call and self.schemas:
            if token >= nc.SPECIAL_TOKENS:
                return self._content(piece)
            if token == nc.ARGS_ID and self.pending.startswith(dialect.CALLS):
                # Mixed framing: ordinary opener, native argument delimiter.
                self.literal = self.invalid = True
                self.pending = ''
                return []
        before = []
        if self.pending:
            before.append(Event('content', self.pending))
            self.pending = ''
        if token == nc.TOOL_CALLS_ID and not self.reasoning_now:
            if self.in_call:
                self._close()
            self.in_call = True
            self.name = None
            self.body.clear()
        elif self.in_call:
            if token == nc.ARGS_ID and self.name is None:
                try:
                    self.name = self.body.decode('utf-8')
                except UnicodeDecodeError:
                    self.invalid = True
                self.body.clear()
            elif token < nc.SPECIAL_TOKENS:
                self.invalid = True
            else:
                # Decoding with replacement could silently change a command.
                self.body.extend(self.tok.token_bytes(token))
        elif token == nc.THINK_ID:
            self.reasoning_now = True
        elif token == nc.THINK_END_ID:
            self.reasoning_now = False
        elif token == nc.ARGS_ID and not self.reasoning_now:
            self.invalid = True
        elif piece and not self.correcting:
            before.append(Event('reasoning' if self.reasoning_now else 'content', piece))
        return before

    def _add(self, name, arguments):
        if self.required_name is not None and name != self.required_name:
            raise InvalidToolCall('Wrong forced tool.')
        self.schemas.validate(name, arguments)
        self.calls.append(ToolCall(name, arguments))

    def _close(self):
        try:
            value = self.schemas.parse(self.body.decode('utf-8'))
            if self.name is not None:
                self._add(self.name, value)
                return
            if self.correcting:
                raise InvalidToolCall('Correction requires a native argument delimiter.')
            # The alternate native array envelope must be complete and unambiguous.
            if not isinstance(value, list) or not value:
                raise InvalidToolCall('Missing tool arguments.')
            for item in value:
                if not isinstance(item, dict) or item.keys() != {'name', 'arguments'}:
                    raise InvalidToolCall('Invalid tool envelope.')
                args = item['arguments']
                self._add(item['name'], self.schemas.parse(args) if isinstance(args, str) else args)
        except (InvalidToolCall, UnicodeDecodeError):
            self.invalid = True

    def finish(self, finish):
        if finish not in ('stop', 'length', 'tool_json_error'):
            return []
        if self.pending:
            if finish == 'length' and self.pending.startswith(dialect.CALLS) and not self._example(''):
                self.literal = self.invalid = True
            elif finish != 'tool_json_error' and not (self.force or self.correcting):
                return [Event('content', self.pending)]
        if finish == 'tool_json_error' or self.in_call and finish != 'stop':
            self.invalid = True
        elif self.in_call and not self.invalid:
            self._close()
        elif not self.in_call and (self.force or self.correcting):
            self.invalid = True
        if self.invalid:
            return [Event('content', 'Tool call rejected. No tool was run.')]
        return [Event('tool_call', call=call) for call in self.calls]

    def correction(self, prompt, seg, remaining, context):
        """Keep the original token cap across attempts; the note consumes context only."""
        # A tool-shaped suffix after explanatory prose is ambiguous. Never
        # turn such an example into a forced action, or copy literal bytes
        # into a native tool prefix. Regenerate from the original request.
        if self.literal:
            if self.has_prose:
                return None
            seg = ()
        note = self.tok.encode(
            '</s>[INST]The previous tool call was rejected. Nothing ran. Return only the corrected '
            'call or calls. Use declared tool names and JSON objects matching their schemas. '
            'Do not change the requested action.[/INST][THINK][/THINK]' + (self.force or dialect.CALLS),
            parse_special=True)
        if context > 0:
            remaining = min(remaining, context - len(prompt) - len(seg) - len(note))
        if remaining <= 0:
            return None
        return [*prompt, *seg, *note], remaining
