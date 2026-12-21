"""NemoChonk's native control-token protocol. Never infer calls from decoded prose."""
from serve import nemochonk_dialect as dialect
from serve.frontend import Event, ToolCall
from serve.ncx_tool_schema import InvalidToolCall, ToolSchemas
from strata_control import nemochonk_family as nc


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

    @property
    def clean(self):
        return not self.in_call

    @property
    def mode(self):
        # GEN/BGEN after a forced prefix starts inside the name or arguments.
        return 3 if self.name is not None else 2 if self.in_call else 1

    def prime(self):
        self.in_call = True
        self.name = self.required_name

    def feed_token(self, piece, token):
        if self.invalid:
            return []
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
            return [Event('reasoning' if self.reasoning_now else 'content', piece)]
        return []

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
        note = self.tok.encode(
            '</s>[INST]The previous tool call was rejected. Nothing ran. Return only the corrected '
            'call or calls. Use declared tool names and JSON objects matching their schemas. '
            'Do not change the requested action.[/INST][THINK][/THINK]' + (self.force or ''),
            parse_special=True)
        if context > 0:
            remaining = min(remaining, context - len(prompt) - len(seg) - len(note))
        if remaining <= 0:
            return None
        return [*prompt, *seg, *note], remaining
