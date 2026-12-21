import openziti
from zrok2._ziti import load_environment_identity
from zrok2.environment.root import Root


class Listener():
    shrToken: str
    root: Root
    __server: openziti.zitisock.ZitiSocket

    def __init__(self, shrToken: str, root: Root):
        self.shrToken = shrToken
        self.root = root
        self.__server = load_environment_identity(self.root).bind(self.shrToken)
        # binding leaves the socket non-blocking on posix, where the native accept then fails at once when no client is
        # waiting, instead of waiting for one. accept waits, as it does on an ordinary socket.
        self.__server.setblocking(True)

    def __enter__(self) -> openziti.zitisock.ZitiSocket:
        self.listen()
        return self.__server

    def __exit__(self, exception_type, exception_value, exception_traceback):
        self.close()

    def listen(self):
        self.__server.listen()

    def close(self):
        self.__server.close()
