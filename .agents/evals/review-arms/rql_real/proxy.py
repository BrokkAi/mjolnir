#!/usr/bin/env python3
"""Filter and record a session-bound Bifrost MCP connection."""
import argparse
import hashlib
import json
import os
import queue
import signal
import subprocess
import sys
import threading
import time
from datetime import datetime, timezone

TOOLS = frozenset('query_code query_code_diagnostics flow_query analyze_diff blast_radius search_symbols get_symbol_locations get_symbol_sources get_summaries scan_usages_by_location get_declarations_by_location get_definitions_by_location get_type_by_location usage_graph get_symbol_ancestors list_function_sources'.split())


def encoded(value):
    return json.dumps(value, separators=(',', ':'), ensure_ascii=True, allow_nan=False, sort_keys=True)


def main():
    parser = argparse.ArgumentParser()
    for name in ('binary', 'root', 'cache', 'log', 'session', 'diff', 'base', 'intro', 'binary-sha256', 'binary-version'):
        parser.add_argument('--' + name, required=True)
    args = parser.parse_args()
    env = dict(os.environ, BIFROST_CACHE_DIR=args.cache, BIFROST_CACHE_GC='0',
               BIFROST_OPEN_PACKS_OFFLINE='1', BIFROST_SEMANTIC_PACK_DOWNLOAD='off')
    child = subprocess.Popen([args.binary, '--root', args.root, '--mcp', 'extended|symbol|diff'],
                             stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=env, start_new_session=True)
    pending = {}
    queued = {}
    lock = threading.Lock()
    child_lock = threading.Lock()
    output_lock = threading.Lock()
    ready = threading.Event()
    stopped = threading.Event()
    closing = threading.Event()
    teardown_lock = threading.Lock()
    probe_id = '__review_arms_readiness__'

    def log(**values):
        row = dict(ts=datetime.now(timezone.utc).isoformat(), session=args.session,
                   diff=args.diff, arm='R-real', intro=args.intro, base=args.base,
                   bifrost=dict(binary_sha256=args.binary_sha256, version=args.binary_version,
                                toolsets='extended|symbol|diff'), **values)
        with lock, open(args.log, 'a', encoding='utf-8') as output:
            output.write(encoded(row) + '\n')

    def teardown(client_close):
        # The first caller exits the process. Later callers block here instead
        # of returning, so the main thread cannot end the interpreter (and kill
        # the daemon thread doing the teardown) before cleanup finishes.
        teardown_lock.acquire()
        closing.set()
        ready.set()
        terminated = False
        try:
            os.killpg(child.pid, signal.SIGTERM)
            terminated = True
        except ProcessLookupError:
            pass
        try:
            code = child.wait(timeout=5)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(child.pid, signal.SIGKILL)
                terminated = True
            except ProcessLookupError:
                pass
            code = child.wait()
        log(event='exit', code=code)
        own_signal = terminated and code in (-signal.SIGTERM, -signal.SIGKILL)
        os._exit(0 if client_close and (code == 0 or own_signal) else 1)

    def send_child(message):
        with child_lock:
            child.stdin.write((encoded(message) + '\n').encode())
            child.stdin.flush()

    def send_client(message):
        with output_lock:
            sys.stdout.buffer.write((encoded(message) + '\n').encode())
            sys.stdout.buffer.flush()

    def response_reader():
        try:
            for line in child.stdout:
                message = json.loads(line)
                identifier = message.get('id')
                if identifier == probe_id:
                    reasons = message.get('result', {}).get('_meta', {}).get('io.bifrost/incomplete', {}).get('completion', {}).get('reasons', [])
                    if 'workspace_not_ready' not in reasons:
                        if message.get('error') or message.get('result', {}).get('isError'):
                            raise RuntimeError('readiness probe failed: ' + encoded(message))
                        ready.set()
                    else:
                        if closing.wait(1):
                            break
                        send_child({'jsonrpc':'2.0','id':probe_id,'method':'tools/call','params':{'name':'query_code','arguments':{'match':{'kind':'function'},'limit':1}}})
                    continue
                with lock:
                    request = pending.pop(identifier, None) if 'id' in message else None
                if request and request['method'] == 'tools/list' and 'result' in message:
                    message['result']['tools'] = [t for t in message['result']['tools'] if t.get('name') in TOOLS]
                delivered = True
                try:
                    send_client(message)
                except (BrokenPipeError, OSError):
                    delivered = False
                if request and request['method'] == 'tools/call':
                    result = message.get('result', {})
                    body = result.get('structuredContent') or {}
                    reasons = result.get('_meta', {}).get('io.bifrost/incomplete', {}).get('completion', {}).get('reasons', [])
                    diagnostics = body.get('diagnostics', [])
                    codes = {d.get('code') for d in diagnostics if isinstance(d, dict) and d.get('code')}
                    top_reasons = body.get('incomplete_reasons', [])
                    for item in top_reasons if isinstance(top_reasons, list) else []:
                        reason = item.get('code') or item.get('reason') if isinstance(item, dict) else item
                        if isinstance(reason, str):
                            reasons.append(reason)
                    incomplete = body.get('complete') is False or bool(reasons) or any(isinstance(d, dict) and d.get('impact') == 'incomplete' for d in diagnostics)
                    complete = body.get('complete') is True
                    if request['tool'] == 'flow_query':
                        values = body.get('results', [])
                        incomplete |= body.get('kind') in ('incomplete', 'unsupported')
                        incomplete |= any(isinstance(v, dict) and isinstance(v.get('completeness'), dict) and v['completeness'].get('kind') != 'complete' for v in values)
                    if request['tool'] == 'blast_radius':
                        analysis = body.get('analysis', {})
                        if isinstance(analysis, dict):
                            incomplete |= analysis.get('graph_completion') == 'incomplete' or bool(analysis.get('paths_outside_file_graph'))
                            complete = analysis.get('graph_completion') == 'complete' and not analysis.get('paths_outside_file_graph')
                            for reason in analysis.get('incomplete_reasons', []):
                                if isinstance(reason, str):
                                    reasons.append(reason)
                            incomplete |= bool(analysis.get('incomplete_reasons'))
                    if request['tool'] == 'analyze_diff':
                        analysis = body.get('call_analysis', {})
                        incomplete |= any(isinstance(v, dict) and v.get('complete') is False for v in analysis.values()) if isinstance(analysis, dict) else False
                        endpoints = body.get('endpoints', {})
                        incomplete |= any(isinstance(v, dict) and v.get('complete') is False for v in endpoints.values()) if isinstance(endpoints, dict) else False
                        for reason in body.get('incomplete', []):
                            if isinstance(reason, dict) and reason.get('reason'):
                                reasons.append(reason['reason'])
                        incomplete |= bool(reasons or body.get('incomplete_reasons'))
                    log(rpc_id=identifier, tool=request['tool'], arguments=request['arguments'],
                        arguments_sha256=hashlib.sha256(encoded(request['arguments']).encode()).hexdigest(),
                        pinned={'base':args.base,'target':args.intro} if request['tool'] in ('analyze_diff','blast_radius') else None,
                        wall_ms=round((time.monotonic()-request['start'])*1000),
                        status='disconnected' if not delivered else 'rpc_error' if 'error' in message else 'is_error' if result.get('isError') else 'ok',
                        rows=len(body['results']) if isinstance(body.get('results'), list) else None,
                        truncated=body.get('truncated'), completeness='incomplete' if incomplete else 'complete' if complete else 'unknown',
                        diagnostic_codes=sorted(codes),
                        incomplete_reasons=reasons, response_bytes=len(line),
                        text_bytes=len(encoded(result.get('content', [])).encode()),
                        structured_bytes=len(encoded(body).encode()), delivered=delivered)
                if not delivered:
                    teardown(False)
        finally:
            stopped.set()
            ready.set()
            if not closing.is_set():
                log(event='unexpected_exit')
                teardown(False)

    log(event='start')
    reader = threading.Thread(target=response_reader, daemon=True)
    reader.start()
    calls = queue.Queue()

    def call_sender():
        probed = False
        while True:
            item = calls.get()
            if item is None:
                return
            message, record = item
            if not probed:
                start = time.monotonic()
                try:
                    send_child({'jsonrpc':'2.0','id':probe_id,'method':'tools/call','params':{'name':'query_code','arguments':{'match':{'kind':'function'},'limit':1}}})
                except BrokenPipeError:
                    if not closing.is_set():
                        raise
                    return
                ready.wait()
                if stopped.is_set() or closing.is_set():
                    return
                log(event='ready', wall_ms=round((time.monotonic()-start)*1000))
                probed = True
            if closing.is_set():
                return
            with child_lock:
                with lock:
                    if queued.pop(message['id'], None) is None:
                        continue
                    pending[message['id']] = record
                try:
                    child.stdin.write((encoded(message) + '\n').encode())
                    child.stdin.flush()
                    log(rpc_id=message['id'], tool=record['tool'], arguments=record['arguments'],
                        arguments_sha256=hashlib.sha256(encoded(record['arguments']).encode()).hexdigest(),
                        pinned={'base': args.base, 'target': args.intro} if record['tool'] in ('analyze_diff', 'blast_radius') else None,
                        status='forwarded', delivered=False)
                except BrokenPipeError:
                    if not closing.is_set():
                        raise

    sender = threading.Thread(target=call_sender, daemon=True)
    sender.start()
    try:
        for line in sys.stdin.buffer:
            message = json.loads(line)
            method = message.get('method')
            identifier = message.get('id')
            if identifier == probe_id:
                raise ValueError('reserved request id')
            if method is not None and method not in ('initialize', 'ping', 'tools/list', 'tools/call') and not (isinstance(method, str) and method.startswith('notifications/')):
                rejected = {'jsonrpc': '2.0', 'id': identifier,
                            'error': {'code': -32601, 'message': 'method not permitted'}}
                if 'id' in message:
                    send_client(rejected)
                log(rpc_id=identifier, method=method, status='rejected', delivered='id' in message)
                continue
            if method == 'notifications/cancelled':
                request_id = message.get('params', {}).get('requestId')
                with child_lock:
                    with lock:
                        cancelled = queued.pop(request_id, None)
                    if cancelled is None:
                        child.stdin.write((encoded(message) + '\n').encode())
                        child.stdin.flush()
                if cancelled is not None:
                    log(rpc_id=request_id, tool=cancelled['tool'], arguments=cancelled['arguments'],
                        status='cancelled', delivered=False)
                continue
            if method == 'tools/call':
                params = message.get('params', {})
                name = params.get('name')
                arguments = params.get('arguments', {})
                if name not in TOOLS or not isinstance(arguments, dict) or (name in ('analyze_diff','blast_radius') and any(k in arguments and arguments[k] != v for k,v in (('base',args.base),('target',args.intro)))):
                    rejected = {'jsonrpc':'2.0','id':identifier,'error':{'code':-32602,'message':'tool or endpoint not permitted'}}
                    send_client(rejected)
                    log(rpc_id=identifier, tool=name, arguments=arguments,
                        arguments_sha256=hashlib.sha256(encoded(arguments).encode()).hexdigest(),
                        pinned=None, wall_ms=0, status='rejected', rows=None, truncated=None,
                        completeness='unknown', diagnostic_codes=[], incomplete_reasons=[],
                        response_bytes=len((encoded(rejected) + '\n').encode()), text_bytes=0,
                        structured_bytes=0, delivered=True)
                    continue
                if name in ('analyze_diff','blast_radius'):
                    arguments.update(base=args.base,target=args.intro)
                    params['arguments'] = arguments
                record = dict(method=method, tool=name, arguments=arguments, start=time.monotonic())
                with lock:
                    queued[identifier] = record
                calls.put((message, record))
                continue
            else:
                record = dict(method=method)
            if 'id' in message and method is not None:
                with lock:
                    pending[identifier] = record
            send_child(message)
    finally:
        teardown(True)


if __name__ == '__main__':
    main()
