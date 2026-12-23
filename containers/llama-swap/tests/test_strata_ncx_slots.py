"""Run against a patched release with STRATA_TERMINAL=/path/to/terminal.

Real HTTP server and StrataEngine, with a deterministic native-protocol subprocess.
No GPU/model downloads; the fixture refuses GEN and unimplemented batch extensions.
"""
from __future__ import annotations

import base64
import concurrent.futures
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from unittest import mock

TERMINAL = Path(os.environ.get("STRATA_TERMINAL", "/opt/strata/terminal"))
sys.path[:0] = [str(TERMINAL), str(TERMINAL / "tools")]
from serve import nemochonk_kind, server
from serve.test_nemochonk_serve_e2e import Harness, get_json, post_error, post_json, post_sse


NATIVE = r'''import json, pathlib, queue, sys, threading, time
args = sys.argv[1:]
def arg(key): return args[args.index(key) + 1]
assert arg('--slots') == '2', args
scripts = json.loads(pathlib.Path(arg('--script')).read_text())
record = pathlib.Path(arg('--record'))
release = record.parent / 'release'
admit_release = record.parent / 'admit-release'
commands, stopping = queue.Queue(), threading.Event()
def reader():
    for line in sys.stdin:
        if line.strip() == 'STOP': stopping.set()
        else: commands.put(line.strip())
    commands.put('QUIT')
threading.Thread(target=reader, daemon=True).start()
def log(event, **data):
    with record.open('a') as out: out.write(json.dumps(dict(event=event, **data)) + '\n')
def emit(text): print(text, flush=True)
kv = arg('--kv-type') if '--kv-type' in args else 'bf16'
emit(f'INFO engine=ncx-serve-0 arch=nemochonk backend=hip batch_slots=2 slot_read=1 kv={kv} images=1')
emit('READY 4096 stop')
active, held, serial = {}, {}, 0
while True:
    try: line = commands.get(timeout=.01)
    except queue.Empty: line = ''
    if line == 'QUIT': break
    if line.startswith('BSTOP '):
        slot = int(line.split()[1])
        log('BSTOP', slot=slot)
        if slot in active:
            state = active.pop(slot)
            held[slot] = state['prompt'] + state['out'][:-1] if state['out'] else []
            if '--retain' in args:
                held[slot] = state['prompt'][:4096]
            emit(f"BDONE {slot} {len(state['out'])} cancel 0 read=3 hits=1 lookups=2 held={len(held[slot])}")
    elif line:
        f = line.split()
        log('command', head=f[:-1], prompt=f[-1])
        if f[0] != 'BGEN':
            emit('ERR unsupported native command ' + f[0]); continue
        slot, limit = int(f[1]), int(f[2])
        prompt = [int(t) for t in f[-1].split(',')]
        keys = f[3:-1]
        if any(k.split('=')[0] not in ('temperature','top_p','top_k','min_p','seed','image','speculative','tool_json') for k in keys):
            emit('ERR unsupported native sampling key'); continue
        for key in keys:
            if key.startswith('image='):
                path = key[6:].replace('%20', ' ').replace('%25', '%')
                if not pathlib.Path(path).is_file(): raise RuntimeError('image file vanished before admission')
                log('image', path=path)
        if 1000 + ord('!') in prompt:
            emit('ERR invalid prompt'); continue
        stopping.clear()
        log('admitting', slot=slot)
        while '--stall-admission' in args and not admit_release.exists() and not stopping.is_set():
            emit(f'PP 1 {len(prompt)} 1 1'); time.sleep(.01)
        cache = held.get(slot, [])
        reused = 0
        for a, b in zip(cache, prompt[:-1]):
            if a != b: break
            reused += 1
        emit(f"DONE 0 {len(prompt)} 0 0 {'stopped' if stopping.is_set() else 'length'} 0 0 {reused} 0 0")
        if stopping.is_set():
            emit(f'BADM {slot} 0'); log('aborted', slot=slot); continue
        assert slot not in active
        active[slot] = dict(prompt=prompt, out=[], tokens=list(scripts[serial % len(scripts)])[:limit])
        serial += 1
        emit(f'BADM {slot} 1')
        # Keep the first read in flight while the later one can finish.
        active[slot]['held'] = '--hold-first' in args and serial == 1
        count = (4096 if '--retain' in args else 1) if active[slot]['held'] else len(prompt) - reused
        emit(f'BPP {slot} {count}')
        log('admitted', slot=slot, reused=reused, active=sorted(active))
    if release.exists():
        for slot in list(active):
            state = active[slot]
            if state['held']: continue
            if not state['tokens']:
                held[slot] = active.pop(slot)['prompt']
                emit(f"BDONE {slot} 0 length 0 read=3 hits=1 lookups=2 held={len(held[slot])}")
                continue
            token = state['tokens'].pop(0)
            state['out'].append(token)
            emit(f'BT {slot} {token}')
            if not state['tokens'] or token == 2:
                held[slot] = state['prompt'] + state['out'][:-1]
                finish = 'stop' if token == 2 else 'length'
                if '--fail-grammar-first' in args and serial == 1:
                    finish = 'tool_json_error'
                emit(f"BDONE {slot} {len(state['out'])} {finish} 7 read=5 hits=5 lookups=7")
                log('done', slot=slot)
                del active[slot]
'''


def events(h):
    if not h.record_path.exists():
        return []
    return [json.loads(line) for line in h.record_path.read_text().splitlines()]


def until(predicate, seconds=4):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        result = predicate()
        if result:
            return result
        time.sleep(.01)
    raise AssertionError("native protocol fixture did not reach expected state")


def harness(root, *, extra=None, scripts=None):
    h = Harness(root, scripts or ['[THINK]Plan.[/THINK]Answer.</s>', 'Second.</s>'],
                cfg_extra={"parallel": 2, "backend": "hip"}, extra_args=extra,
                env={"STRATA_PARALLEL_SOLO": "1", "STRATA_COALESCE_PREFILL": "2"})
    h.exe.write_text('#!' + sys.executable + '\n' + NATIVE)
    h.exe.chmod(0o755)
    return h


def picture(width=28):
    from PIL import Image
    image = io.BytesIO()
    Image.new('RGB', (width, 28), 'red').save(image, format='PNG')
    url = 'data:image/png;base64,' + base64.b64encode(image.getvalue()).decode()
    return {'type': 'image_url', 'image_url': {'url': url}}


class NativeSlots(unittest.TestCase):
    def test_http_overlapping_reasoning_sampling_metrics_and_cache(self):
        with tempfile.TemporaryDirectory() as td:
            h = harness(Path(td), extra=['--kv-type', 'int8'])
            with h, concurrent.futures.ThreadPoolExecutor(2) as pool:
                self.addCleanup(h.proc.stdout.close)
                def request(text, **extra):
                    return post_json(h.base + '/v1/chat/completions', {
                        'messages': [{'role': 'user', 'content': text}], 'max_tokens': 128, **extra})
                first = pool.submit(request, 'first', temperature=.2, top_p=.5, top_k=7, min_p=.02, seed=9)
                until(lambda: any(e['event'] == 'admitted' for e in events(h)))
                second = pool.submit(request, 'second')
                until(lambda: any(e.get('active') == [0, 1] for e in events(h)))
                def reading():
                    metrics = get_json(h.base + '/metrics')
                    slots = metrics['live']['slots']
                    if all(s['state'] == 'reading' and s.get('prompt_read') == s['prompt_tokens'] for s in slots):
                        return metrics
                metrics = until(reading)
                self.assertEqual(metrics['engine']['batch_slots'], 2)
                self.assertEqual(metrics['engine']['kv'], 'int8')
                self.assertIs(metrics['engine']['images'], True)
                self.assertEqual(metrics['engine']['max_context'], 4096)
                self.assertEqual(len(metrics['live']['slots']), 2)
                self.assertFalse(first.done())
                (Path(td) / 'release').touch()
                one, two = first.result(5), second.result(5)
                self.assertEqual(one['choices'][0]['message']['content'], 'Answer.')
                self.assertEqual(one['choices'][0]['message']['reasoning_content'], 'Plan.')
                self.assertEqual(two['choices'][0]['message']['content'], 'Second.')
                commands = [e for e in events(h) if e['event'] == 'command']
                self.assertTrue(all(e['head'][0] == 'BGEN' for e in commands))
                self.assertEqual(commands[0]['head'][3:], ['temperature=0.2', 'top_p=0.5', 'top_k=7', 'min_p=0.02', 'seed=9'])
                request('first', temperature=0)
                admitted = [e for e in events(h) if e['event'] == 'admitted']
                self.assertEqual(admitted[-1]['slot'], admitted[0]['slot'])
                self.assertGreater(admitted[-1]['reused'], 0)
                code, error = post_error(h.base + '/v1/chat/completions', {
                    'messages': [{'role': 'user', 'content': 'x'}],
                    'prediction': {'type': 'content', 'content': 'predicted'}, 'temperature': 0})
                self.assertEqual(code, 400)
                self.assertIn('prediction', str(error))

    def test_tool_prefill_commits_without_sampling_and_reuses_only_the_prefix(self):
        with tempfile.TemporaryDirectory() as td:
            h = harness(Path(td), scripts=['OK</s>'])
            with h:
                self.addCleanup(h.proc.stdout.close)
                (Path(td) / 'release').touch()
                url = h.base + '/v1/chat/completions'
                msgs = [{'role': 'user', 'content': 'file mail'},
                        {'role': 'assistant', 'content': '', 'tool_calls': [
                            {'type': 'function', 'id': k, 'function': {'name': 'lookup', 'arguments': '{}'}}
                            for k in ('a', 'b')]},
                        {'role': 'tool', 'tool_call_id': 'a', 'content': 'mail ' * 120}]
                warm = dict(messages=msgs, sibyl_tool_prefill=True, max_tokens=1)
                self.assertEqual(post_error(url, dict(warm, stream=True))[0], 409)
                result = post_json(url, warm)
                self.assertEqual(result['usage']['completion_tokens'], 0)
                self.assertEqual(result['choices'][0]['message']['content'], '')
                self.assertEqual(next(e['head'][2] for e in events(h) if e['event'] == 'command'), '0')
                msgs.append({'role': 'tool', 'tool_call_id': 'b', 'content': 'complete'})
                self.assertEqual(post_json(url, dict(messages=msgs))['choices'][0]['message']['content'], 'OK')
                self.assertGreater([e for e in events(h) if e['event'] == 'admitted'][-1]['reused'], 500)

    def test_tool_prefill_cannot_evict_and_foreground_cancels_it(self):
        with tempfile.TemporaryDirectory() as td:
            engine = self.direct(harness(Path(td)))
            self.addCleanup(engine.close)
            engine.slot_held[:] = [[11] * 2800, [12] * 3000]
            cancel = threading.Event()
            self.assertTrue(engine.tool_prefill_available(cancel))
            with engine.slot_cv:
                with self.assertRaises(server.ModelBusy):
                    engine._ncx_admit([13] * 3100, cancel)
                self.assertEqual(engine._ncx_admit([11] * 3100, cancel), 0)
                engine.slot_busy[0] = True
                self.assertIsNone(engine._ncx_admit([12] * 3100, threading.Event()))
                self.assertTrue(cancel.is_set())
                engine.slot_busy[0] = False
            engine.release_prepare(cancel)

    def test_speculation_refuses_duplicate_then_yields_to_foreground(self):
        with tempfile.TemporaryDirectory() as td:
            h = harness(Path(td), scripts=['OK</s>'])
            with h, concurrent.futures.ThreadPoolExecutor(3) as pool:
                self.addCleanup(h.proc.stdout.close)
                url = h.base + '/v1/chat/completions'
                prep = {'messages': [{'role': 'user', 'content': 'handoff'}], 'sibyl_prepare': True}
                first = pool.submit(post_error, url, prep)
                until(lambda: any(e['event'] == 'admitted' for e in events(h)))
                self.assertEqual(post_error(url, prep)[0], 409)
                peers = [pool.submit(post_json, url, {'messages': [{'role': 'user', 'content': text}]})
                         for text in ('ordinary', 'urgent')]
                until(lambda: any(e['event'] == 'BSTOP' for e in events(h)))
                (Path(td) / 'release').touch()
                self.assertEqual(first.result(5)[0], 409)
                for peer in peers:
                    self.assertEqual(peer.result(5)['choices'][0]['message']['content'], 'OK')

    def test_speculation_cannot_evict_either_parked_chat(self):
        with tempfile.TemporaryDirectory() as td:
            engine = self.direct(harness(Path(td)))
            self.addCleanup(engine.close)
            engine.slot_held[:] = [[11] * 2800, [12] * 3000]
            self.assertFalse(engine.claim_prepare(threading.Event()))
            engine.slot_held[1] = []
            cancel = threading.Event()
            self.assertTrue(engine.claim_prepare(cancel))
            with engine.slot_cv:
                self.assertEqual(engine._ncx_admit([11] * 2801, cancel), 1)
                engine.slot_busy[1] = True
                self.assertEqual(engine._ncx_admit([11] * 2801, threading.Event()), 0)
                self.assertFalse(cancel.is_set())
                self.assertIsNone(engine._ncx_admit([13] * 30, threading.Event()))
                self.assertTrue(cancel.is_set())

    def test_approvals_leave_the_long_conversation_warm(self):
        with tempfile.TemporaryDirectory() as td:
            h = harness(Path(td), scripts=['OK</s>'])
            engine = self.direct(h)
            self.addCleanup(engine.close)
            (Path(td) / 'release').touch()

            def run(prompt):
                list(engine.generate(prompt, 8, {}, threading.Event()))
                return [e for e in events(h) if e['event'] == 'admitted'][-1]

            header = [1001] * 300
            chat = header + [1002] * 3200
            first = run(chat)
            # A template match, repeated approval and larger tool check
            # must all leave the chat's original slot available.
            for size in (406, 406, 2259):
                side = run(header + [1003] * (size - len(header)))
                self.assertNotEqual(first['slot'], side['slot'])
            resumed = run(chat + [1004])
            self.assertEqual(resumed['slot'], first['slot'])
            self.assertGreaterEqual(resumed['reused'], len(chat))

    def test_stream_prefill_is_opt_in_and_separates_cached_work(self):
        with tempfile.TemporaryDirectory() as td:
            h = harness(Path(td), scripts=['Answer.</s>'])
            (Path(td) / 'release').touch()
            with h:
                self.addCleanup(h.proc.stdout.close)
                url = h.base + '/v1/chat/completions'
                req = {'messages': [{'role': 'user', 'content': 'go' * 1500}]}
                plain = post_sse(url, req)
                self.assertFalse(any('sibyl_progress' in c for c in plain))
                items = post_sse(url, dict(req, sibyl_progress=True, stream_options={'include_usage': True}))
                frames = [c for c in items if 'sibyl_progress' in c]
                self.assertTrue(all(c['choices'] == [] for c in frames))
                start, end = [c['sibyl_progress'] for c in frames]
                self.assertGreater(start['cached'], 0)
                self.assertEqual(start['read'], 0)
                self.assertEqual(end['read'] + end['cached'], end['total'])
                self.assertEqual(end['total'], items[-1]['usage']['prompt_tokens'])
                self.assertEqual(''.join(c['choices'][0]['delta'].get('content') or ''
                                         for c in items if c['choices']).strip(), 'Answer.')

    def test_disconnect_keeps_only_committed_checkpoint_for_retry(self):
        with tempfile.TemporaryDirectory() as td:
            h = harness(Path(td), extra=['--hold-first', '--retain'])
            engine = self.direct(h)
            self.addCleanup(engine.close)
            prompt = [1100] * 9000
            cancel = threading.Event()
            cancel._sibyl_progress = True
            request = engine.generate(prompt, 128, {}, cancel)
            for _ in request:
                if getattr(cancel, '_sibyl_read', {}).get('read') == 4096:
                    break
            request.close()
            until(lambda: not any(engine.slot_busy))
            self.assertIn(prompt[:4096], engine.slot_held)
            (Path(td) / 'release').touch()
            list(engine.generate(prompt, 128, {}, threading.Event()))
            self.assertEqual(engine.last['reused'], 4096)
            self.assertEqual(engine.last['prompt_read'], 4904)

    def test_retry_waits_only_for_own_draining_slot(self):
        with tempfile.TemporaryDirectory() as td:
            engine = self.direct(harness(Path(td)))
            self.addCleanup(engine.close)
            prompt = [1100] * 4096
            with engine.slot_cv:
                engine.slot_prompt[0] = prompt
                engine.slot_busy[0] = True
                engine.slot_releasing.add(0)
                deadline = time.monotonic() + 2
                self.assertIsNone(engine.pick_slot(prompt, deadline))
                self.assertEqual(engine.pick_slot([1101] * 4096, deadline), 1)
                self.assertEqual(engine.pick_slot(prompt, time.monotonic() - 1), 1)

    def test_ncx_cache_pressure_and_busy_slots(self):
        with tempfile.TemporaryDirectory() as td:
            engine = self.direct(harness(Path(td)))
            self.addCleanup(engine.close)
            short = [11] * 1600
            chat = short + [12] * 1200
            other = [13] * 3700
            with engine.slot_cv:
                engine.slot_held[:] = [other, chat]
                engine.slot_used[:] = [1, 2]
                # No empty slot: protect the larger cache, not the newer one.
                self.assertEqual(engine.pick_slot([14] * 350), 1)
                self.assertEqual(engine.pick_slot(other[:-10] + [15]), 0)
                engine.slot_held[0] = []
                # Even a long shared instruction block is not a reason
                # to sacrifice the chat for a small auxiliary request.
                self.assertEqual(engine.pick_slot(short + [16]), 0)
                self.assertEqual(engine.pick_slot(chat + [17]), 1)
                engine.slot_busy[0] = True
                self.assertEqual(engine.pick_slot(short), 1)
                engine.slot_busy[1] = True
                self.assertIsNone(engine.pick_slot(short))

    def test_http_image_path_survives_admission_and_bad_request_recovers(self):
        image = picture()
        with tempfile.TemporaryDirectory(prefix='ncx images ') as td:
            h = harness(Path(td), scripts=['Picture.</s>'])
            (Path(td) / 'release').touch()
            with h:
                self.addCleanup(h.proc.stdout.close)
                result = post_json(h.base + '/v1/chat/completions', {'messages': [{'role': 'user', 'content': [
                    {'type': 'text', 'text': 'Describe'}, image]}]})
                self.assertEqual(result['choices'][0]['message']['content'], 'Picture.')
                self.assertTrue(any(e['event'] == 'image' for e in events(h)))
                code, _ = post_error(h.base + '/v1/chat/completions', {'messages': [{'role': 'user', 'content': '!'}]})
                self.assertEqual(code, 400)
                result = post_json(h.base + '/v1/chat/completions', {'messages': [{'role': 'user', 'content': 'recover'}]})
                self.assertEqual(result['choices'][0]['message']['content'], 'Picture.')

    def test_browser_screenshots_keep_their_tool_role_and_image_order(self):
        with tempfile.TemporaryDirectory() as td:
            h = harness(Path(td), scripts=['Picture.</s>'])
            (Path(td) / 'release').touch()
            with h:
                self.addCleanup(h.proc.stdout.close)
                parts = [{'type': 'text', 'text': 'literal [IMG] before'}, picture(56),
                         {'type': 'text', 'text': 'after'}]
                messages = [
                    {'role': 'user', 'content': 'Inspect'},
                    {'role': 'assistant', 'content': '', 'tool_calls': [
                        {'type': 'function', 'id': 'shot', 'function': {'name': 'browser_exec', 'arguments': '{}'}}]},
                    {'role': 'tool', 'tool_call_id': 'shot', 'content': parts},
                ]
                for followup in (False, True):
                    if followup:
                        messages[0]['content'] = [picture(), {'type': 'text', 'text': 'Inspect'}]
                        parts.extend([picture(84), {'type': 'text', 'text': 'end'}])
                        messages.extend([{'role': 'assistant', 'content': 'Picture.'},
                                         {'role': 'user', 'content': 'Compare'}])
                    post_json(h.base + '/v1/chat/completions', {'messages': messages})
                    command = [e for e in events(h) if e['event'] == 'command'][-1]
                    ids = list(map(int, command['prompt'].split(',')))
                    self.assertEqual([i for i in ids if i in (10, 13)],
                                     [10, 13, 10, 10, 13, 10, 10, 10, 13] if followup else [10, 10, 13])
                    prompt = h.tok.decode(ids)
                    screen = h.tok.decode([10, 10, 13])
                    extra = h.tok.decode([10, 10, 10, 13]) + 'end' if followup else ''
                    self.assertIn(f'[TOOL_RESULTS]literal [IMG] before{screen}after{extra}[/TOOL_RESULTS]', prompt)
                    self.assertNotIn('data:image/', prompt)

    def direct(self, h):
        cfg = json.loads(h.cfg_path.read_text())
        return server.StrataEngine(str(h.exe), ['--serve', *cfg['args'], '--slots', '2'])

    def test_cancel_during_admission_drains_done_and_badm(self):
        with tempfile.TemporaryDirectory() as td:
            h = harness(Path(td), extra=['--stall-admission'])
            engine = self.direct(h)
            cancel = threading.Event()
            try:
                with concurrent.futures.ThreadPoolExecutor(1) as pool:
                    work = pool.submit(lambda: list(engine.generate([1001, 1002], 10, {}, cancel)))
                    until(lambda: any(e['event'] == 'admitting' for e in events(h)))
                    cancel.set()
                    self.assertEqual([t for t in work.result(3) if t is not None], [])
                self.assertEqual(engine.slot_busy, [False, False])
                (Path(td) / 'admit-release').touch()
                (Path(td) / 'release').touch()
                self.assertTrue(list(engine.generate([1003, 1004], 10, {}, threading.Event())))
            finally:
                engine.close()

    def test_short_turn_finishes_during_peer_read_then_cancel_and_reuse(self):
        with tempfile.TemporaryDirectory() as td:
            h = harness(Path(td), extra=['--hold-first'])
            engine = self.direct(h)
            cancel = threading.Event()
            (Path(td) / 'release').touch()
            def run(prompt, event):
                tokens = list(engine.generate(prompt, 128, {}, event))
                return tokens, dict(engine.last)
            try:
                with concurrent.futures.ThreadPoolExecutor(2) as pool:
                    long = pool.submit(run, [1100] * 1024, cancel)
                    try:
                        until(lambda: any(s.get('prompt_read') == 1 for s in engine.slots_view()))
                        tokens, short = pool.submit(run, [1003, 1004], threading.Event()).result(3)
                        self.assertTrue(tokens)
                        self.assertEqual(short['prompt_read'], 2)
                        self.assertEqual(short['prompt_ms'], 5)
                        self.assertFalse(long.done())
                        self.assertIn(1, [s.get('prompt_read') for s in engine.slots_view()])
                    finally:
                        cancel.set()
                    tokens, partial = long.result(3)
                    self.assertEqual(tokens, [])
                    self.assertEqual(partial['finish'], 'cancel')
                    self.assertEqual(partial['prompt_read'], 1)
                    self.assertEqual(partial['prompt_ms'], 3)
                    tokens, fresh = run([1100] * 1025, threading.Event())
                    self.assertTrue(tokens)
                    self.assertEqual(fresh['reused'], 0)
                    self.assertEqual(fresh['prompt_read'], 1025)
            finally:
                engine.close()

    def test_cancel_idle_slot_does_not_stop_sibling_and_metrics_are_own(self):
        with tempfile.TemporaryDirectory() as td:
            h = harness(Path(td))
            engine = self.direct(h)
            cancel = threading.Event()
            try:
                with concurrent.futures.ThreadPoolExecutor(2) as pool:
                    def run(prompt, event):
                        tokens = list(engine.generate(prompt, 128, {}, event))
                        return tokens, dict(engine.last)
                    first = pool.submit(run, [1001, 1002], cancel)
                    until(lambda: any(e['event'] == 'admitted' for e in events(h)))
                    second = pool.submit(run, [1003, 1004], threading.Event())
                    until(lambda: any(e.get('active') == [0, 1] for e in events(h)))
                    cancel.set()
                    tokens, stats = first.result(2)
                    self.assertFalse(tokens)
                    self.assertEqual(stats['finish'], 'cancel')
                    self.assertEqual(stats['generated'], 0)
                    self.assertFalse(second.done())
                    (Path(td) / 'release').touch()
                    tokens, stats = second.result(4)
                    self.assertTrue(tokens)
                    self.assertEqual(stats['generated'], len(tokens))
                    self.assertEqual(stats['hits'], 5)
                    self.assertEqual(stats['lookups'], 7)
                    self.assertEqual(stats['prompt_read'], 2)
                    self.assertEqual(stats['prompt_ms'], 5)
                    self.assertEqual(stats['decode_ms'], 7)
            finally:
                engine.close()

    def test_native_silence_timeout_ends_stuck_slot(self):
        with tempfile.TemporaryDirectory() as td:
            h = harness(Path(td))
            engine = self.direct(h)
            engine.silence_s = .05
            try:
                with mock.patch.object(server, 'PP_CHUNK_MAX', 1):
                    with self.assertRaises(server.EngineSilent):
                        list(engine.generate([1001, 1002], 10, {}, threading.Event()))
                self.assertFalse(engine.alive())
            finally:
                engine.close()

    def test_prefill_through_native_server(self):
        launcher = Path(__file__).resolve().parents[1] / "strata-launch.py"
        if not launcher.is_file():
            launcher = TERMINAL.parent / "launch.py"
        cmd = [sys.executable, str(launcher), "--print-config", "--root", str(TERMINAL.parent),
               "--alias", "test", "--port", "8888", "--gpus", "0", "--context", "262144",
               "--pack", "/models/native.strata", "--parallel", "2", "--family"]
        for size in (None, "2048", "4096"):
            flags = ["--prefill", size] if size else []
            cfg = json.loads(subprocess.check_output([*cmd, "nemochonk", "--kv", "int8", *flags]))
            args = nemochonk_kind.engine_args(cfg, announce=False)
            self.assertEqual([args[i + 1] for i, arg in enumerate(args) if arg == "--tmax"],
                             [size] if size else [])
            self.assertEqual(args[args.index("--slots") + 1], "2")
            self.assertEqual(args[args.index("--kv-type") + 1], "int8")
            self.assertNotIn("--dynamic-prefill", args)
        cfg = json.loads(subprocess.check_output([*cmd, "nemochonk", "--dynamic-prefill"]))
        args = nemochonk_kind.engine_args(cfg, announce=False)
        self.assertIn("--dynamic-prefill", args)
        self.assertNotIn("--tmax", args)
        self.assertNotIn("NCX_BATCH_MOE", cfg["env"])
        peer = json.loads(subprocess.check_output([*cmd, "nemochonk", "--dynamic-prefill", "--hip-peer"]))
        env = server.child_env(peer)
        self.assertEqual(env["HIP_VISIBLE_DEVICES"], "0,1")
        self.assertEqual(env["NCX_HIP_PEER_DEVICE"], "1")
        self.assertEqual(env["NCX_HIP_PEER_MIB"], "8192")
        self.assertNotIn("--peer-device", nemochonk_kind.engine_args(peer, announce=False))
        for flags in ([], ["--dynamic-prefill", "--gpus", "1"], ["--dynamic-prefill", "--parallel", "1"]):
            bad = subprocess.run([*cmd, "nemochonk", "--hip-peer", *flags], capture_output=True)
            self.assertNotEqual(bad.returncode, 0)
            self.assertIn(b"--hip-peer", bad.stderr)
        for flag, key, value in (("--no-weighted-prefill", "NCX_WEIGHTED_PREFILL", "0"),
                                 ("--no-tail-cache", "NCX_TAIL_CACHE", "0"),
                                 ("--batch-moe", "NCX_BATCH_MOE", "1")):
            policy = json.loads(subprocess.check_output([*cmd, "nemochonk", "--dynamic-prefill", flag]))
            self.assertEqual(policy["env"], {**cfg["env"], key: value})
            for invalid in ([flag], ["--dynamic-prefill", "--parallel", "1", flag]):
                bad = subprocess.run([*cmd, "nemochonk", *invalid], capture_output=True)
                self.assertNotEqual(bad.returncode, 0)
                self.assertIn(flag.encode(), bad.stderr)
        for flags in (["inkling"], ["qwen4"], ["nemochonk", "--prefill", "4096"]):
            bad = subprocess.run([*cmd, *flags, "--dynamic-prefill"], capture_output=True)
            self.assertNotEqual(bad.returncode, 0)
            self.assertIn(b"--dynamic-prefill", bad.stderr)
        for family, size in (("nemochonk", "3072"), ("inkling", "2048"), ("qwen4", "4096")):
            bad = subprocess.run([*cmd, family, "--prefill", size], capture_output=True)
            self.assertNotEqual(bad.returncode, 0)
            self.assertIn(b"--prefill", bad.stderr)

    def test_native_config_limits(self):
        cfg = {'arch': 'nemochonk', 'backend': 'hip', 'args': ['--model', 'native.strata'], 'parallel': 2}
        with mock.patch.object(nemochonk_kind, 'memory_args', side_effect=lambda args, *a: args):
            self.assertEqual(nemochonk_kind.engine_args(cfg)[-2:], ['--slots', '2'])
            with self.assertRaisesRegex(ValueError, '1 or 2'):
                nemochonk_kind.engine_args({**cfg, 'parallel': 3})
            self.assertNotIn('--slots', nemochonk_kind.engine_args({**cfg, 'parallel': 1}))

    def test_idle_time_is_not_charged_to_new_admission(self):
        with tempfile.TemporaryDirectory() as td:
            h = harness(Path(td), extra=['--stall-admission'])
            engine = self.direct(h)
            engine.silence_s = .05
            cancel = threading.Event()
            try:
                engine.protocol_at = time.monotonic() - 1000
                with concurrent.futures.ThreadPoolExecutor(1) as pool, mock.patch.object(server, 'PP_CHUNK_MAX', 1):
                    work = pool.submit(lambda: list(engine.generate([1001, 1002], 10, {}, cancel)))
                    until(lambda: any(e['event'] == 'admitting' for e in events(h)))
                    cancel.set()
                    self.assertEqual([t for t in work.result(3) if t is not None], [])
            finally:
                engine.close()


if __name__ == '__main__':
    unittest.main()
