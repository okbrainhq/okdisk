"""Extra read-only DAV protocol cases. No fixtures are created or modified.

Run against a scratch native daemon, giving a non-empty file with a content SHA:
    python3 linux/tests/native_dav_protocol_cases.py PORT /photos/sample.txt
"""
import argparse
import http.client
import xml.etree.ElementTree as ET

D = '{DAV:}'


def run_cases(request, path):
    """request(method, target, headers, body) -> (status, lowercase headers, bytes)."""
    def call(method, target=path, headers=None, body=b''):
        return request(method, target, headers or {}, body)

    def propfind(selectors, target=path):
        body = f'<propfind xmlns="DAV:">{selectors}</propfind>'.encode('utf-8')
        return call('PROPFIND', target, {'Depth': '0', 'Content-Type': 'application/xml'}, body)

    def propstats(selectors, target=path):
        status, _, body = propfind(selectors, target)
        assert status == 207, (status, body)
        responses = ET.fromstring(body).findall(D + 'response')
        assert len(responses) == 1
        return {x.findtext(D + 'status'): list(x.find(D + 'prop'))
                for x in responses[0].findall(D + 'propstat')}

    yes, no = 'HTTP/1.1 200 OK', 'HTTP/1.1 404 Not Found'
    ns = 'urn:example:a&b"c'
    stats = propstats('<prop><getetag/><getcontentlength/>'
                      '<a:getetag xmlns:a="urn:example:a&amp;b&quot;c"/>'
                      '<unknown xmlns=""/><xml:lang/></prop>')
    assert {e.tag for e in stats[yes]} == {D + 'getetag', D + 'getcontentlength'}
    assert {e.tag for e in stats[no]} == {'{' + ns + '}getetag', 'unknown',
                                         '{http://www.w3.org/XML/1998/namespace}lang'}
    props = propstats('<propname/>')[yes]
    assert props and all(not list(e) and not e.text for e in props)
    stats = propstats('<include><current-user-privilege-set/><unknown/></include><allprop/>')
    privilege = next(e for e in stats[yes] if e.tag == D + 'current-user-privilege-set')
    assert privilege.find('./' + D + 'privilege/' + D + 'read') is not None
    assert [e.tag for e in stats[no]] == [D + 'unknown']
    stats = propstats('<prop><resourcetype/><getcontentlength/></prop>', '/')
    assert stats[yes][0].find(D + 'collection') is not None
    assert [e.tag for e in stats[no]] == [D + 'getcontentlength']

    for selectors in ('<allprop/><propname/>', '<prop><a><b/></a></prop>', '<prop/>oops'):
        assert propfind(selectors)[0] == 400
    assert propfind('<prop>' + '<resourcetype/>' * 65 + '</prop>')[0] == 413
    assert call('PROPFIND', '/', {'Depth': '0'}, b'<!DOCTYPE propfind><propfind xmlns="DAV:"><allprop/></propfind>')[0] == 400
    status, _, body = call('PROPFIND', '/', {'Depth': 'infinity'})
    assert status == 403 and ET.fromstring(body).find(D + 'propfind-finite-depth') is not None
    for invalid in ('/a%2Fb', '/%5C', '/%00', '/%2e', '/a/../b', '/a//b', '/trailing%',
                    '/%C0%AF', '/%ED%A0%80', '/%F4%90%80%80', '/%FF', '/%EF%BF%BE'):
        assert call('HEAD', invalid)[0] == 400, invalid

    status, h, body = call('HEAD')
    assert status == 200 and not body
    tag = h['etag']
    size = int(h['content-length'])
    assert size > 0
    assert call('GET', headers={'If-None-Match': '"other,tag", W/' + tag, 'Range': 'bytes=0-0'})[0] == 304
    assert call('HEAD', headers={'If-Match': 'W/' + tag})[0] == 412
    assert call('HEAD', headers={'Range': 'bytes=0-0'})[0] == 200
    if 'last-modified' in h:
        assert call('HEAD', headers={'If-Modified-Since': h['last-modified']})[0] == 304
        assert call('HEAD', headers={'If-Modified-Since': h['last-modified'], 'If-None-Match': '"other"'})[0] == 200
    for range_header in ('bytes=0-0', 'bytes=-1'):
        status, h, body = call('GET', headers={'If-Range': tag, 'Range': range_header})
        assert status == 206 and len(body) == 1
        i = 0 if range_header == 'bytes=0-0' else size - 1
        assert h['content-range'] == f'bytes {i}-{i}/{size}'
    for range_header in (f'bytes={size}-', 'bytes=-0', 'bytes=0-1,2-3', 'bytes=18446744073709551616-'):
        status, h, body = call('GET', headers={'Range': range_header})
        assert status == 416 and h['content-range'] == f'bytes */{size}' and not body


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('port', type=int)
    parser.add_argument('file_path', help='percent-encoded DAV file path')
    args = parser.parse_args()

    def exchange(method, target, headers, body):
        conn = http.client.HTTPConnection('127.0.0.1', args.port, timeout=20)
        try:
            conn.request(method, target, body, headers)
            r = conn.getresponse()
            return r.status, {k.lower(): v for k, v in r.getheaders()}, r.read()
        finally:
            conn.close()

    run_cases(exchange, args.file_path)
    print('DAV protocol cases passed')
