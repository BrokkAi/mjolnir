"""Go production string-literal extractor (stdlib only)."""
import re

IDRE = re.compile(r"[A-Za-z_\u0080-\U0010ffff][A-Za-z0-9_\u0080-\U0010ffff]*")
NUM = re.compile(r"[0-9][A-Za-z0-9_.]*")
SIMPLE = {"a": "\a", "b": "\b", "f": "\f", "n": "\n", "r": "\r", "t": "\t",
          "v": "\v", "\\": "\\", "'": "'", '"': '"'}


def unquote(body):
    if "\\" not in body:
        return body
    out = []
    i, n = 0, len(body)
    while i < n:
        c = body[i]
        if c != "\\":
            out.append(c)
            i += 1
            continue
        i += 1
        e = body[i]
        if e in SIMPLE:
            out.append(SIMPLE[e])
            i += 1
        elif e == "x":
            out.append(chr(int(body[i + 1:i + 3], 16)))
            i += 3
        elif e == "u":
            out.append(chr(int(body[i + 1:i + 5], 16)))
            i += 5
        elif e == "U":
            out.append(chr(int(body[i + 1:i + 9], 16)))
            i += 9
        elif e in "01234567":
            out.append(chr(int(body[i:i + 3], 8)))
            i += 3
        else:
            out.append("\\" + e)
            i += 1
    return "".join(out)


def lex(src):
    toks = []
    i, n, line = 0, len(src), 1
    while i < n:
        c = src[i]
        if c == "\n":
            line += 1
            i += 1
        elif c in " \t\r":
            i += 1
        elif src.startswith("//", i):
            j = src.find("\n", i)
            i = n if j < 0 else j
        elif src.startswith("/*", i):
            j = src.find("*/", i + 2)
            j = n if j < 0 else j + 2
            line += src.count("\n", i, j)
            i = j
        elif c == '"':
            j = i + 1
            while src[j] != '"':
                j += 2 if src[j] == "\\" else 1
            toks.append(("str", unquote(src[i + 1:j]), line))
            i = j + 1
        elif c == "`":
            j = src.find("`", i + 1)
            toks.append(("str", src[i + 1:j].replace("\r", ""), line))
            line += src.count("\n", i, j)
            i = j + 1
        elif c == "'":
            j = i + 1
            while src[j] != "'":
                j += 2 if src[j] == "\\" else 1
            toks.append(("rune", unquote(src[i + 1:j]), line))
            i = j + 1
        else:
            m = IDRE.match(src, i)
            if m:
                toks.append(("id", m.group(0), line))
                i = m.end()
                continue
            m = NUM.match(src, i)
            if m:
                toks.append(("num", m.group(0), line))
                i = m.end()
                continue
            toks.append(("p", c, line))
            i += 1
    return toks


def extract(src):
    """Return list of (text, line, fn, kind) kind in lit|concat."""
    toks = lex(src)
    n = len(toks)
    out = []
    depth = 0          # brace depth
    paren = 0
    cur_fn = None
    fn_depth = 0
    pending = None
    i = 0
    while i < n:
        k, t, ln = toks[i]
        if k == "id" and t == "func" and depth == 0 and pending is None:
            # func name( / func (recv) name(
            j = i + 1
            name = ""
            if j < n and toks[j][1] == "(":
                q = j
                d = 0
                recv = ""
                while q < n:
                    if toks[q][1] == "(":
                        d += 1
                    elif toks[q][1] == ")":
                        d -= 1
                        if d == 0:
                            break
                    elif toks[q][0] == "id":
                        recv = toks[q][1]
                    q += 1
                j = q + 1
                name = recv + "."
            if j < n and toks[j][0] == "id":
                name += toks[j][1]
            pending = name
            paren = 0
            i += 1
            continue
        if k == "p":
            if t == "(":
                paren += 1
            elif t == ")":
                paren -= 1
            elif t == "{":
                prev = toks[i - 1][1] if i else ""
                if pending is not None and paren <= 0 and prev not in ("interface", "struct"):
                    cur_fn = pending
                    fn_depth = depth + 1
                    pending = None
                depth += 1
            elif t == "}":
                if cur_fn is not None and depth == fn_depth:
                    cur_fn = None
                depth -= 1
            elif t == ";" and pending is not None and paren <= 0:
                pending = None
        elif k == "rune":
            # `[4]byte{'M', 'J', 'T', 'D'}`: a byte string spelled as runes.
            if i == 0 or toks[i - 1][1] in "{,":
                j, chars = i, []
                while j < n and toks[j][0] == "rune":
                    chars.append(toks[j][1])
                    j += 1
                    if j < n and toks[j][1] == ",":
                        j += 1
                if len(chars) >= 3 and (i == 0 or toks[i - 1][1] == "{"):
                    out.append(("".join(chars), ln, cur_fn if cur_fn is not None else "<pkg>", "runes"))
                i = j
                continue
        elif k == "str":
            fn = cur_fn if cur_fn is not None else "<pkg>"
            out.append((t, ln, fn, "lit"))
            if i + 1 < n and toks[i + 1][:2] == ("p", "+"):
                parts = [t]
                j = i + 1
                while j < n and toks[j][:2] == ("p", "+"):
                    j += 1
                    if j < n and toks[j][0] == "str":
                        parts.append(toks[j][1])
                        j += 1
                        continue
                    parts.append("\0")
                    d = 0
                    prevln = toks[j][2] if j < n else ln
                    while j < n:
                        kk, tt, ll = toks[j]
                        if kk == "p":
                            if tt in "([{":
                                d += 1
                            elif tt in ")]}":
                                if d == 0:
                                    break
                                d -= 1
                            elif d == 0 and tt in "+,;":
                                break
                        if d == 0 and ll > prevln:
                            break
                        prevln = ll
                        j += 1
                if len(parts) > 1:
                    out.append(("".join(parts), ln, fn, "concat"))
        i += 1
    return out
