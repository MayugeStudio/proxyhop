"""proxyhop — a local proxy that picks the right upstream for where you are.

Set ``HTTPS_PROXY`` to proxyhop once and never change it again: proxyhop works
out per connection whether your corporate or campus proxy is reachable, and
goes straight out when it is not.
"""

from .config import Config, ConfigError, Profile, Upstream
from .router import Decision, Router
from .server import ProxyServer

__version__ = "0.1.0"

__all__ = [
    "Config",
    "ConfigError",
    "Decision",
    "Profile",
    "ProxyServer",
    "Router",
    "Upstream",
    "__version__",
]
