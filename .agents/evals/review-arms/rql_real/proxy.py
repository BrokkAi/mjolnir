#!/usr/bin/env python3
"""Filter and record a session-bound Bifrost MCP connection."""
import argparse
from collections import deque
import hashlib
import json
import os
import select
import selectors
import signal
import subprocess
import sys
import time
from datetime import datetime, timezone

from bifrost import child_environment, host_settings, launch

TOOLS = frozenset('query_code query_code_diagnostics flow_query analyze_diff blast_radius search_symbols get_symbol_locations get_symbol_sources get_summaries scan_usages_by_location get_declarations_by_location get_definitions_by_location get_type_by_location usage_graph get_symbol_ancestors list_function_sources'.split())
# A transport buffer watermark, not a limit on a message or number of calls.
# A single line can exceed it; reads resume when the other side drains.
HIGH_WATER = 1024 * 1024
PROBE_ID = '__review_arms_readiness__'


def encoded(value):
    return json.dumps(value, separators=(',', ':'), ensure_ascii=True, allow_nan=False, sort_keys=True)


def completion(message, line, request, args):
    result = message.get('result', {})
    body = result.get('structuredContent') or {}
    reasons = list(result.get('_meta', {}).get('io.bifrost/incomplete', {}).get('completion', {}).get('reasons', []))
    diagnostics = body.get('diagnostics', [])
    codes = {d.get('code') for d in diagnostics if isinstance(d, dict) and d.get('code')}
    top_reasons = body.get('incomplete_reasons', [])
    for item in top_reasons if isinstance(top_reasons, list) else []:
        reason = (item.get('code') or item.get('reason')) if isinstance(item, dict) else item
        if isinstance(reason, str):
            reasons.append(reason)
    incomplete = body.get('complete') is False or bool(reasons) or any(isinstance(d, dict) and d.get('impact') == 'incomplete' for d in diagnostics)
    complete = body.get('complete') is True
    if request['tool'] == 'flow_query':
        values = body.get('results', [])
        incomplete |= body.get('kind') in ('incomplete', 'unsupported')
        incomplete |= any(isinstance(v, dict) and isinstance(v.get('completeness'), dict) and v['completeness'].get('kind') != 'complete' for v in values)
        complete = (body.get('kind') == 'answered' and isinstance(values, list) and bool(values)
                    and all(isinstance(v, dict) and isinstance(v.get('completeness'), dict)
                            and v['completeness'].get('kind') == 'complete' for v in values))
    if request['tool'] == 'blast_radius':
        analysis = body.get('analysis', {})
        if isinstance(analysis, dict):
            incomplete |= analysis.get('graph_completion') == 'incomplete' or bool(analysis.get('paths_outside_file_graph'))
            complete = analysis.get('graph_completion') == 'complete' and not analysis.get('paths_outside_file_graph')
            reasons.extend(x for x in analysis.get('incomplete_reasons', []) if isinstance(x, str))
            incomplete |= bool(analysis.get('incomplete_reasons'))
    if request['tool'] == 'analyze_diff':
        analysis = body.get('call_analysis', {})
        incomplete |= isinstance(analysis, dict) and analysis.get('status') == 'incomplete'
        incomplete |= any(isinstance(v, dict) and v.get('complete') is False for v in analysis.values()) if isinstance(analysis, dict) else False
        complete = (isinstance(analysis, dict) and analysis.get('status') == 'complete'
                    and all(isinstance(analysis.get(key), dict) and analysis[key].get('complete') is True
                            for key in ('base', 'target')))
        endpoints = body.get('endpoints', {})
        incomplete |= any(isinstance(v, dict) and v.get('complete') is False for v in endpoints.values()) if isinstance(endpoints, dict) else False
        for reason in body.get('incomplete', []):
            if isinstance(reason, dict) and reason.get('reason'):
                reasons.append(reason['reason'])
        incomplete |= bool(reasons or body.get('incomplete_reasons'))
    return dict(rpc_id=message.get('id'), tool=request['tool'], arguments=request['arguments'],
                arguments_sha256=hashlib.sha256(encoded(request['arguments']).encode()).hexdigest(),
                pinned={'base': args.base, 'target': args.intro} if request['tool'] in ('analyze_diff', 'blast_radius') else None,
                wall_ms=round((time.monotonic()-request['start'])*1000),
                status='rpc_error' if 'error' in message else 'is_error' if result.get('isError') else 'ok',
                rows=len(body['results']) if isinstance(body.get('results'), list) else None,
                truncated=body.get('truncated'), completeness='incomplete' if incomplete else 'complete' if complete else 'unknown',
                diagnostic_codes=sorted(codes), incomplete_reasons=reasons, response_bytes=len(line),
                text_bytes=len(encoded(result.get('content', [])).encode()),
                structured_bytes=len(encoded(body).encode()), delivered=True)


def main():
    parser = argparse.ArgumentParser()
    for name in ('binary', 'root', 'cache', 'log', 'session', 'diff', 'base', 'intro', 'binary-sha256', 'binary-version'):
        parser.add_argument('--' + name, required=True)
    parser.add_argument('--bifrost-environment', help='JSON host settings from the session assignment')
    args = parser.parse_args()
    settings = json.loads(args.bifrost_environment) if args.bifrost_environment is not None else host_settings()
    # Step 1 saw 24/52 queries reach 60 seconds; 300 seconds completed them.
    env = child_environment(args.cache, settings, '300')
    # Wake the selector and let the ordinary teardown path own signal cleanup.
    signal_read, signal_write = os.pipe()
    for fd in (signal_read, signal_write):
        os.set_blocking(fd, False)
        os.set_inheritable(fd, False)
    previous_wakeup = signal.set_wakeup_fd(signal_write)
    previous_handlers = {sig: signal.signal(sig, lambda _sig, _frame: None)
                         for sig in (signal.SIGTERM, signal.SIGHUP)}
    child = launch(args.binary, ['--root', args.root, '--mcp', 'extended|symbol|diff'],
                   args.cache, settings, '300', stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                   start_new_session=True)
    client_in, client_out = sys.stdin.fileno(), sys.stdout.fileno()
    child_in, child_out = child.stdin.fileno(), child.stdout.fileno()
    fds = (client_in, client_out, child_in, child_out)
    selector = selectors.DefaultSelector()
    buffers = {client_in: bytearray(), child_out: bytearray()}
    # Frames retain their boundaries so partially written responses can be
    # reported as disconnected when the connection closes.
    outbound = {client_out: deque(), child_in: deque()}
    sizes = {client_out: 0, child_in: 0}
    queued = {}
    pending = {}
    ready = False
    probe_active = False
    probe_due = None
    probe_started = None
    log_failed = False

    def log(**values):
        nonlocal log_failed
        row = dict(ts=datetime.now(timezone.utc).isoformat(), session=args.session,
                   diff=args.diff, arm='R-real', intro=args.intro, base=args.base,
                   bifrost=dict(binary_sha256=args.binary_sha256, version=args.binary_version,
                                toolsets='extended|symbol|diff', environment=settings,
                                request_budget_secs=env['BIFROST_MCP_REQUEST_BUDGET_SECS']), **values)
        try:
            with open(args.log, 'a', encoding='utf-8') as output:
                output.write(encoded(row) + '\n')
        except (OSError, ValueError) as error:
            log_failed = True
            print(f'proxy telemetry: {error}', file=sys.stderr, flush=True)
            raise

    def enqueue(fd, message, receipt=None):
        data = (encoded(message) + '\n').encode()
        outbound[fd].append([memoryview(data), receipt])
        sizes[fd] += len(data)

    def forward(message, record=None):
        identifier = message.get('id')
        if record is not None:
            pending[identifier] = record
        enqueue(child_in, message)
        if record and record['method'] == 'tools/call':
            log(rpc_id=identifier, tool=record['tool'], arguments=record['arguments'],
                arguments_sha256=hashlib.sha256(encoded(record['arguments']).encode()).hexdigest(),
                pinned={'base': args.base, 'target': args.intro} if record['tool'] in ('analyze_diff', 'blast_radius') else None,
                status='forwarded', delivered=False)

    def send_probe():
        nonlocal probe_active, probe_started, probe_due
        if probe_started is None:
            probe_started = time.monotonic()
        forward({'jsonrpc':'2.0', 'id':PROBE_ID, 'method':'tools/call',
                 'params':{'name':'query_code', 'arguments':{'match':{'kind':'callable'}, 'limit':1}}})
        probe_active, probe_due = True, None

    def client_message(message):
        nonlocal probe_started
        method, identifier = message.get('method'), message.get('id')
        if identifier == PROBE_ID:
            raise ValueError('reserved request id')
        if method is not None and method not in ('initialize', 'ping', 'tools/list', 'tools/call') and not (isinstance(method, str) and method.startswith('notifications/')):
            receipt = dict(rpc_id=identifier, method=method, status='rejected', delivered=True)
            if 'id' in message:
                enqueue(client_out, {'jsonrpc':'2.0', 'id':identifier,
                                     'error':{'code':-32601, 'message':'method not permitted'}}, receipt)
                log(**{**receipt, 'delivered':False})
            else:
                log(**{**receipt, 'delivered':False})
            return
        if method == 'notifications/cancelled':
            request_id = message.get('params', {}).get('requestId')
            item = queued.pop(request_id, None)
            if item:
                record = item[1]
                log(rpc_id=request_id, tool=record['tool'], arguments=record['arguments'], status='cancelled', delivered=False)
            else:
                forward(message)
            return
        if method == 'tools/call':
            params = message.get('params', {})
            name = params.get('name')
            arguments = params.get('arguments', {})
            if name not in TOOLS or not isinstance(arguments, dict) or (name in ('analyze_diff', 'blast_radius') and any(k in arguments and arguments[k] != v for k, v in (('base', args.base), ('target', args.intro)))):
                rejected = {'jsonrpc':'2.0', 'id':identifier, 'error':{'code':-32602, 'message':'tool or endpoint not permitted'}}
                receipt = dict(rpc_id=identifier, tool=name, arguments=arguments,
                               arguments_sha256=hashlib.sha256(encoded(arguments).encode()).hexdigest(), pinned=None,
                               wall_ms=0, status='rejected', rows=None, truncated=None, completeness='unknown',
                               diagnostic_codes=[], incomplete_reasons=[],
                               response_bytes=len((encoded(rejected) + '\n').encode()),
                               text_bytes=0, structured_bytes=0, delivered=True)
                enqueue(client_out, rejected, receipt)
                log(**{**receipt, 'delivered':False})
                return
            if name in ('analyze_diff', 'blast_radius'):
                arguments.update(base=args.base, target=args.intro)
                params['arguments'] = arguments
            record = dict(method=method, tool=name, arguments=arguments, start=time.monotonic())
            if identifier in queued or identifier in pending:
                raise ValueError('duplicate in-flight request id')
            if ready:
                forward(message, record)
            else:
                queued[identifier] = (message, record)
                if not probe_active and probe_due is None:
                    send_probe()
            return
        record = {'method':method} if 'id' in message and method is not None else None
        forward(message, record)
        if method == 'notifications/initialized' and not ready and not probe_active and probe_due is None:
            send_probe()

    def child_message(message, line):
        nonlocal ready, probe_active, probe_due
        identifier = message.get('id')
        if identifier == PROBE_ID:
            probe_active = False
            reasons = message.get('result', {}).get('_meta', {}).get('io.bifrost/incomplete', {}).get('completion', {}).get('reasons', [])
            if 'workspace_not_ready' in reasons:
                probe_due = time.monotonic() + 1
            elif message.get('error') or message.get('result', {}).get('isError'):
                raise RuntimeError('readiness probe failed: ' + encoded(message))
            else:
                ready = True
                log(event='ready', wall_ms=round((time.monotonic()-probe_started)*1000))
                while queued:
                    identifier = next(iter(queued))
                    call, record = queued.pop(identifier)
                    forward(call, record)
            return
        request = pending.get(identifier) if 'id' in message else None
        if request and request['method'] == 'tools/list' and 'result' in message:
            message['result']['tools'] = [t for t in message['result']['tools'] if t.get('name') in TOOLS]
        receipt = completion(message, line, request, args) if request and request['method'] == 'tools/call' else None
        enqueue(client_out, message, receipt)
        if request is not None:
            pending.pop(identifier, None)
        if receipt:
            log(**{**receipt, 'delivered':False})

    def write_ready(fd):
        frame, receipt = outbound[fd][0]
        count = os.write(fd, frame)
        sizes[fd] -= count
        if count == len(frame):
            outbound[fd].popleft()
            if receipt:
                log(**receipt)
        else:
            outbound[fd][0][0] = frame[count:]

    def update(fd, events):
        try:
            key = selector.get_key(fd)
        except KeyError:
            if events:
                selector.register(fd, events)
        else:
            if events:
                selector.modify(fd, events)
            else:
                selector.unregister(fd)

    client_close = False
    failure = None
    try:
        for fd in fds:
            os.set_blocking(fd, False)
        selector.register(signal_read, selectors.EVENT_READ)
        log(event='start')
        while True:
            if child.poll() is not None:
                failure = 'Bifrost exited unexpectedly'
                break
            if probe_due is not None and time.monotonic() >= probe_due:
                send_probe()
            # During readiness, queued calls are bounded only by this writer's
            # own pipelining; keep reading so cancellation can reach the queue.
            paused_client = sizes[child_in] >= HIGH_WATER
            update(client_in, 0 if paused_client else selectors.EVENT_READ)
            update(child_out, 0 if sizes[client_out] >= HIGH_WATER else selectors.EVENT_READ)
            update(child_in, selectors.EVENT_WRITE if outbound[child_in] else 0)
            update(client_out, selectors.EVENT_WRITE if outbound[client_out] else 0)
            # POLLHUP remains observable even when input reads are paused. This
            # lets a disconnected writer tear down a saturated connection.
            if paused_client:
                poller = select.poll()
                poller.register(client_in, select.POLLHUP | select.POLLERR)
                if any(event & (select.POLLHUP | select.POLLERR) for _, event in poller.poll(0)):
                    client_close = True
                    break
            timeout = max(0, probe_due - time.monotonic()) if probe_due is not None else None
            # Observe child exit even while output reads are paused.
            timeout = min(timeout, 1) if timeout is not None else 1
            events = selector.select(timeout)
            if any(key.fd == signal_read for key, _ in events):
                signals = os.read(signal_read, 4096)
                failure = 'terminated by signal ' + ','.join(str(value) for value in signals)
                break
            for key, mask in events:
                fd = key.fd
                if mask & selectors.EVENT_WRITE:
                    write_ready(fd)
                if mask & selectors.EVENT_READ:
                    chunk = os.read(fd, 65536)
                    if not chunk:
                        client_close = fd == client_in
                        if not client_close:
                            failure = 'Bifrost closed stdout'
                        raise EOFError()
                    buffers[fd].extend(chunk)
                    while b'\n' in buffers[fd]:
                        line, _, rest = buffers[fd].partition(b'\n')
                        buffers[fd] = bytearray(rest)
                        message = json.loads(line)
                        if fd == client_in:
                            client_message(message)
                        else:
                            child_message(message, line + b'\n')
    except EOFError:
        pass
    except Exception as error:
        failure = str(error)
        print(f'proxy: {error}', file=sys.stderr, flush=True)
    finally:
        # Freeze signal delivery while cleanup runs; signals that arrived just
        # as the client closed still make this an interrupted connection.
        watched_signals = {signal.SIGTERM, signal.SIGHUP}
        previous_mask = signal.pthread_sigmask(signal.SIG_BLOCK, watched_signals)
        try:
            remaining_signals = list(os.read(signal_read, 4096))
        except BlockingIOError:
            remaining_signals = []
        remaining_signals.extend(int(sig) for sig in signal.sigpending() if sig in watched_signals)
        if remaining_signals:
            failure = 'terminated by signal ' + ','.join(str(value) for value in remaining_signals)
            client_close = False
        # A single terminal path owns the process group even if logging failed.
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
        # The leader may exit on SIGTERM while a descendant ignores it.
        try:
            os.killpg(child.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        while outbound[client_out]:
            try:
                write_ready(client_out)
            except Exception:
                break
        for _, receipt in outbound[client_out]:
            if receipt:
                try:
                    log(**{**receipt, 'status':'disconnected', 'delivered':False})
                except Exception:
                    pass
        for identifier, record in list(pending.items()) + [(identifier, item[1]) for identifier, item in queued.items()]:
            if record.get('method') != 'tools/call':
                continue
            try:
                log(rpc_id=identifier, tool=record['tool'], arguments=record['arguments'],
                    arguments_sha256=hashlib.sha256(encoded(record['arguments']).encode()).hexdigest(),
                    pinned={'base': args.base, 'target': args.intro}
                           if record['tool'] in ('analyze_diff', 'blast_radius') else None,
                    wall_ms=round((time.monotonic()-record['start'])*1000),
                    status='disconnected', delivered=False)
            except Exception:
                pass
        try:
            log(event='exit', code=code, failure=failure)
        except Exception:
            pass
        selector.close()
        signal.set_wakeup_fd(previous_wakeup)
        for sig, handler in previous_handlers.items():
            signal.signal(sig, handler)
        os.close(signal_read)
        os.close(signal_write)
        signal.pthread_sigmask(signal.SIG_SETMASK, previous_mask)
        own_signal = terminated and code in (-signal.SIGTERM, -signal.SIGKILL)
    return 0 if client_close and not failure and not log_failed and (code == 0 or own_signal) else 1


if __name__ == '__main__':
    sys.exit(main())
