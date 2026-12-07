"""Verify the version reported by a native plugin through CPA's registration call."""
import base64
import ctypes
import json
from pathlib import Path
import sys
import tempfile


class Buffer(ctypes.Structure):
    _fields_ = [('ptr', ctypes.c_void_p), ('length', ctypes.c_size_t)]


def verify(version, library):
    plugin = ctypes.CDLL(str(library.resolve()))
    call = plugin.cliproxyPluginCall
    call.argtypes = [ctypes.c_char_p, ctypes.c_char_p, ctypes.c_size_t, ctypes.POINTER(Buffer)]
    call.restype = ctypes.c_int
    free = plugin.cliproxyPluginFree
    free.argtypes = [ctypes.c_void_p, ctypes.c_size_t]
    free.restype = None
    shutdown = plugin.cliproxyPluginShutdown
    shutdown.argtypes = []
    shutdown.restype = None
    with tempfile.TemporaryDirectory() as directory:
        database = (Path(directory) / 'version-check.db').as_posix()
        config = f'db_path: {json.dumps(database)}'.encode()
        payload = json.dumps({
            'config_yaml': base64.b64encode(config).decode(),
            'schema_version': 6,
        }).encode()
        output = Buffer()
        try:
            code = call(b'plugin.register', payload, len(payload), ctypes.byref(output))
            reply = json.loads(ctypes.string_at(output.ptr, output.length))
            if code or not reply.get('ok'):
                raise ValueError(f'{library} registration failed: {reply}')
            metadata = reply['result']['metadata']
            if (metadata['Name'], metadata['Version']) != ('request-recorder', version):
                raise ValueError(f'{library} reports {metadata}, expected version {version}')
            print(f'{library}: request-recorder {version}')
        finally:
            if output.ptr:
                free(output.ptr, output.length)
            shutdown()


if __name__ == '__main__':
    verify(sys.argv[1], Path(sys.argv[2]))
