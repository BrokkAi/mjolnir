#!/usr/bin/env python3
"""Filter and record a session-bound Bifrost MCP connection."""
import argparse
import hashlib
import json
import os
import queue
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
                             stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=env)
    pending = {}
    lock = threading.Lock()
    child_lock = threading.Lock()
    output_lock = threading.Lock()
    ready = threading.Event()
    stopped = threading.Event()
    closing = threading.Event()
    probe_id = '__review_arms_readiness__'

    def log(**values):
        row = dict(ts=datetime.now(timezone.utc).isoformat(), session=args.session,
                   diff=args.diff, arm='R-real', intro=args.intro, base=args.base,
                   bifrost=dict(binary_sha256=args.binary_sha256, version=args.binary_version,
                                toolsets='extended|symbol|diff'), **values)
        with lock, open(args.log, 'a', encoding='utf-8') as output:
            output.write(encoded(row) + '\n')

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
                        time.sleep(1)
                        send_child({'jsonrpc':'2.0','id':probe_id,'method':'tools/call','params':{'name':'query_code','arguments':{'match':{'kind':'function'},'limit':1}}})
                    continue
                with lock:
                    request = pending.pop(identifier, None) if 'id' in message else None
                if request and request['method'] == 'tools/list' and 'result' in message:
                    message['result']['tools'] = [t for t in message['result']['tools'] if t.get('name') in TOOLS]
                send_client(message)
                if request and request['method'] == 'tools/call':
                    result = message.get('result', {})
                    body = result.get('structuredContent') or {}
                    reasons = result.get('_meta', {}).get('io.bifrost/incomplete', {}).get('completion', {}).get('reasons', [])
                    diagnostics = body.get('diagnostics', [])
                    codes = {d.get('code') for d in diagnostics if isinstance(d, dict) and d.get('code')}
                    incomplete = bool(reasons) or any(isinstance(d, dict) and d.get('impact') == 'incomplete' for d in diagnostics)
                    if request['tool'] == 'flow_query':
                        values = body.get('results', [])
                        incomplete |= body.get('kind') in ('incomplete', 'unsupported')
                        incomplete |= any(isinstance(v, dict) and isinstance(v.get('completeness'), dict) and v['completeness'].get('kind') != 'complete' for v in values)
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
                        status='rpc_error' if 'error' in message else 'is_error' if result.get('isError') else 'ok',
                        rows=len(body['results']) if isinstance(body.get('results'), list) else None,
                        truncated=body.get('truncated'), completeness='incomplete' if incomplete else 'unknown',
                        diagnostic_codes=sorted(codes),
                        incomplete_reasons=reasons, response_bytes=len(line),
                        text_bytes=len(encoded(result.get('content', [])).encode()),
                        structured_bytes=len(encoded(body).encode()), delivered=True)
        finally:
            stopped.set()
            ready.set()
            if not closing.is_set():
                log(event='unexpected_exit')
                if child.poll() is None:
                    child.terminate()
                    child.wait()
                os._exit(1)

    log(event='start')
    reader = threading.Thread(target=response_reader)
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
                send_child({'jsonrpc':'2.0','id':probe_id,'method':'tools/call','params':{'name':'query_code','arguments':{'match':{'kind':'function'},'limit':1}}})
                ready.wait()
                if stopped.is_set():
                    return
                log(event='ready', wall_ms=round((time.monotonic()-start)*1000))
                probed = True
            with lock:
                pending[message['id']] = record
            send_child(message)

    sender = threading.Thread(target=call_sender)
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
                calls.put((message, record))
                continue
            else:
                record = dict(method=method)
            if 'id' in message and method is not None:
                with lock:
                    pending[identifier] = record
            send_child(message)
    finally:
        calls.put(None)
        sender.join()
        closing.set()
        child.stdin.close()
        reader.join()
        code = child.wait()
        log(event='exit', code=code)


if __name__ == '__main__':
    main()
