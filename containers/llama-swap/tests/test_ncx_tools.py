"""Exercise Sibyl's tool boundary with the pinned Strata server and native protocol."""
import concurrent.futures
import json
from pathlib import Path
import runpy
import struct
import tempfile
import unittest

from test_strata_ncx_slots import TERMINAL, events, harness, until
from serve.ncx_tools import ToolReply, ToolSchemas
from serve.test_nemochonk_serve_e2e import Harness, post_error, post_json, post_sse, small_tokenizer


BROWSER = {'name': 'browser_exec', 'parameters': {
    'type': 'object', 'required': ['code'], 'additionalProperties': False,
    'properties': {'code': {'type': 'string'}, 'timeout_s': {'type': 'integer', 'minimum': 1}},
}}
TOOLS = [{'type': 'function', 'function': BROWSER}]
REQUEST = {'messages': [{'role': 'user', 'content': 'Inspect the page'}], 'max_tokens': 512, 'tools': TOOLS}
OPEN = '[TOOL_CALLS]browser_exec[ARGS]'
BAD = OPEN + '{"code":"inspect()"))", "timeout_s": 3}'
GOOD = OPEN + '{"code":"inspect()", "timeout_s": 3}'
EOS = '</s>'


def commands(h):
    return [e['head'] for e in events(h) if e['event'] == 'command']


class ToolHTTP(unittest.TestCase):
    def start(self, scripts, *, extra=None, single=False, hold=False):
        directory = tempfile.TemporaryDirectory(ignore_cleanup_errors=True)
        self.addCleanup(directory.cleanup)
        root = Path(directory.name)
        if not hold:
            (root / 'release').touch()
        h = Harness(root, scripts) if single else harness(root, extra=extra, scripts=scripts)
        h.__enter__()
        self.addCleanup(h.proc.stdout.close)
        self.addCleanup(h.__exit__, None, None, None)
        self.url = h.base + '/v1/chat/completions'
        return h

    def test_browser_call_corrected_once_and_charged_to_same_limit(self):
        h = self.start([BAD + EOS, GOOD + EOS])
        response = post_json(self.url, REQUEST)
        choice = response['choices'][0]
        self.assertEqual(choice['finish_reason'], 'tool_calls')
        call, = choice['message']['tool_calls']
        self.assertEqual(call['function']['name'], 'browser_exec')
        self.assertEqual(json.loads(call['function']['arguments']), {'code': 'inspect()', 'timeout_s': 3})
        self.assertNotIn('[TOOL_CALLS]', json.dumps(response))
        first, second = commands(h)
        for head in (first, second):
            self.assertIn('tool_json=1', head)
        sizes = [len(h.tok.encode(x + EOS, parse_special=True)) for x in (BAD, GOOD)]
        self.assertEqual(int(second[2]), REQUEST['max_tokens'] - sizes[0])
        self.assertEqual(response['usage']['completion_tokens'], sum(sizes))

    def test_stream_discards_entire_invalid_group_before_retry(self):
        first = OPEN + '{"code":"do_not_repeat"}' + OPEN + '{"code":"x","timeout_s":"3"}'
        h = self.start(['[THINK]Plan[/THINK]Checking. ' + first + EOS, GOOD + GOOD + EOS])
        stream = post_sse(self.url, REQUEST)
        self.assertNotIn('do_not_repeat', json.dumps(stream))
        self.assertNotIn('[ARGS]', json.dumps(stream))
        choices = [e['choices'][0] for e in stream if e.get('choices')]
        self.assertEqual(''.join(c['delta'].get('content') or '' for c in choices), 'Checking. ')
        self.assertEqual(''.join(c['delta'].get('reasoning_content') or '' for c in choices), 'Plan')
        calls = [tc for c in choices for tc in c['delta'].get('tool_calls', [])]
        self.assertEqual(len({c['id'] for c in calls if c.get('id')}), 2)
        for i in (0, 1):
            args = ''.join(c['function'].get('arguments') or '' for c in calls if c['index'] == i)
            self.assertEqual(json.loads(args), {'code': 'inspect()', 'timeout_s': 3})
        self.assertEqual(choices[-1]['finish_reason'], 'tool_calls')
        self.assertEqual(len(commands(h)), 2)

    def test_repeated_failure_or_prose_never_passes_as_success(self):
        h = self.start([BAD + EOS, BAD + EOS, OPEN + '{}' + EOS, 'Already ran it.' + EOS])
        for _ in range(2):
            stream = post_sse(self.url, REQUEST)
            choices = [e['choices'][0] for e in stream if e.get('choices')]
            self.assertFalse(any(c['delta'].get('tool_calls') for c in choices))
            text = ''.join(c['delta'].get('content') or '' for c in choices)
            self.assertEqual(text, 'Tool call rejected. No tool was run.')
            self.assertNotIn('inspect()', json.dumps(stream))
        self.assertEqual(len(commands(h)), 4)

    def test_truncated_parallel_group_and_disabled_tools_never_execute(self):
        h = self.start([GOOD + GOOD + EOS, GOOD + EOS, 'plain' + EOS])
        limit = len(h.tok.encode(GOOD, parse_special=True)) + 4
        choice = post_json(self.url, {**REQUEST, 'max_tokens': limit})['choices'][0]
        self.assertEqual(choice['finish_reason'], 'length')
        self.assertFalse(choice['message'].get('tool_calls'))
        self.assertNotIn('inspect()', str(choice))
        disabled = post_json(self.url, {**REQUEST, 'tool_choice': 'none'})['choices'][0]
        self.assertFalse(disabled['message'].get('tool_calls'))
        self.assertNotIn('inspect()', str(disabled))
        plain = post_json(self.url, {'messages': REQUEST['messages'], 'tool_json': 3})
        self.assertEqual(plain['choices'][0]['message']['content'], 'plain')
        _, second, third = commands(h)
        self.assertNotIn('tool_json=', str(second + third))

    def test_history_does_not_authorize_a_removed_tool(self):
        h = self.start(['[TOOL_CALLS]removed[ARGS]{}' + EOS, GOOD + EOS])
        messages = [*REQUEST['messages'], {'role': 'assistant', 'tool_calls': [
            {'type': 'function', 'id': 'abc123456', 'function': {'name': 'removed', 'arguments': '{}'}}]},
            {'role': 'tool', 'tool_call_id': 'abc123456', 'content': 'old result'}, *REQUEST['messages']]
        r = post_json(self.url, {**REQUEST, 'messages': messages})
        call, = r['choices'][0]['message']['tool_calls']
        self.assertEqual(call['function']['name'], 'browser_exec')
        self.assertEqual(len(commands(h)), 2)

    def test_invalid_schema_rejected_before_admission(self):
        h = self.start([GOOD + EOS])
        tool = {'name': 'reader', 'parameters': {'$ref': 'file:///invalid'}}
        code, _ = post_error(self.url, {**REQUEST, 'stream': True, 'tools': [{'type': 'function', 'function': tool}]})
        self.assertEqual(code, 400)
        self.assertEqual(commands(h), [])

    def test_native_mask_exhaustion_recovers_without_eos(self):
        h = self.start([OPEN + '{', GOOD + EOS], extra=['--fail-grammar-first'])
        choice = post_json(self.url, REQUEST)['choices'][0]
        self.assertEqual(choice['finish_reason'], 'tool_calls')
        self.assertNotIn('[ARGS]', str(choice))
        self.assertEqual(len(commands(h)), 2)

    def test_forced_mode_survives_single_slot_retry(self):
        h = self.start(['{"code":7}' + EOS, '{"code":"ok"}' + EOS], single=True)
        choice = {'type': 'function', 'function': {'name': 'browser_exec'}}
        r = post_json(self.url, {**REQUEST, 'reasoning_effort': 'none', 'tool_choice': choice})
        call, = r['choices'][0]['message']['tool_calls']
        self.assertEqual(json.loads(call['function']['arguments']), {'code': 'ok'})
        self.assertEqual(len(h.gens()), 2)
        for head, prompt, _ in h.gens():
            self.assertIn('tool_json=3', head)
            self.assertTrue(prompt.endswith(OPEN))

    def test_concurrent_requests_keep_distinct_schemas(self):
        h = self.start([GOOD + EOS, GOOD + EOS, '[TOOL_CALLS]other[ARGS]{}' + EOS], hold=True)
        other = [{'type': 'function', 'function': {'name': 'other'}}]
        with concurrent.futures.ThreadPoolExecutor(2) as pool:
            try:
                a = pool.submit(post_json, self.url, REQUEST)
                until(lambda: len(commands(h)) == 1)
                b = pool.submit(post_json, self.url, {**REQUEST, 'tools': other})
                until(lambda: any(e.get('active') == [0, 1] for e in events(h)))
            finally:
                (h.record_path.parent / 'release').touch()
            for future, name in ((a, 'browser_exec'), (b, 'other')):
                call, = future.result(5)['choices'][0]['message']['tool_calls']
                self.assertEqual(call['function']['name'], name)
        self.assertEqual(len(commands(h)), 3)


class NativeTokens(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.tok = small_tokenizer(self.root)

    def parse(self, script, *, special=True, finish='stop'):
        parser = ToolReply(ToolSchemas([BROWSER]), self.tok)
        output = []
        for t in self.tok.encode(script, parse_special=special):
            emitted = parser.feed_token(self.tok.decode([t]), t)
            self.assertFalse(any(ev.call for ev in emitted))
            output.extend(emitted)
        return output + parser.finish(finish)

    def test_reject_ambiguous_calls_but_preserve_explicit_json(self):
        for script in [OPEN, OPEN + '{"code":"x","code":"y"}', GOOD + ' trailing', GOOD + '[TOOL_CALLS]',
                       '[TOOL_CALLS][{"name":"browser_exec","arguments":{"code":"x"}},{}]',
                       OPEN + '{"code":"x","unknown":42}', OPEN + '{"code":"x","timeout_s":0}']:
            with self.subTest(script=script):
                result, = self.parse(script)
                self.assertIsNone(result.call)
                self.assertIn('rejected', result.text)
        valid, = self.parse('[TOOL_CALLS][{"name":"browser_exec","arguments":{"code":"é"}}]')
        self.assertEqual(valid.call.arguments, {'code': 'é'})
        self.assertEqual(self.parse(GOOD, finish='cancel'), [])

    def test_prose_and_thoughts_cannot_execute(self):
        literal = self.parse(GOOD, special=False)
        self.assertEqual(''.join(e.text for e in literal), GOOD)
        self.assertTrue(all(e.kind == 'content' for e in literal))
        thought = self.parse('[THINK]' + GOOD + '[/THINK]')
        self.assertEqual(''.join(e.text for e in thought), GOOD)
        self.assertTrue(all(e.kind == 'reasoning' for e in thought))

    def test_binary_vocabulary_preserves_split_bytes_and_merges(self):
        launcher = Path(__file__).resolve().parents[1] / 'strata-launch.py'
        if not launcher.is_file():
            launcher = TERMINAL.parent / 'launch.py'
        runpy.run_path(str(launcher))['write_tool_vocab'](self.root, self.tok)
        with (self.root / 'tool-vocab-v1.bin').open('rb') as src:
            magic, size, special = struct.unpack('<8sII', src.read(16))
            self.assertEqual((magic, size, special), (b'NCXTV1\0\0', len(self.tok.tokens), 1000))
            pieces = [src.read(struct.unpack('<I', src.read(4))[0]) for _ in range(size)]
        self.assertFalse(any(pieces[:special]))
        self.assertEqual(b''.join(pieces[special:special + 256]), bytes(range(256)))
        self.assertEqual(pieces[-1], b'hello')


if __name__ == '__main__':
    unittest.main()
