import openziti
from zrok2.environment.root import Root


class Listener():
    shrToken: str
    root: Root
    __server: openziti.zitisock.ZitiSocket

    def __init__(self, shrToken: str, root: Root):
        self.shrToken = shrToken
        self.root = root
        loaded = openziti.load(
            self.root.ZitiIdentityNamed(
                self.root.EnvironmentIdentityName()))
        # openziti 1.7+ returns (ZitiContext, err); older versions return ZitiContext.
        ztx = loaded[0] if isinstance(loaded, tuple) else loaded
        self.__server = ztx.bind(self.shrToken)

    def __enter__(self) -> openziti.zitisock.ZitiSocket:
        self.listen()
        return self.__server

    def __exit__(self, exception_type, exception_value, exception_traceback):
        self.close()

    def listen(self):
        self.__server.listen()

    def close(self):
        self.__server.close()
