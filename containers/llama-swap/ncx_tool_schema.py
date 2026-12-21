"""Strict JSON tool arguments and request-time, offline JSON Schema compilation.

References must be local fragments; inline external schemas under ``$defs``.
Schemas default to draft 2020-12. Declared supported drafts are respected;
``format`` has its standard annotation-only meaning. Omitted parameters allow
only an empty object. Explicit schemas, including boolean schemas, are honored.
"""

import json
import math

from jsonschema import Draft202012Validator, SchemaError, ValidationError
from jsonschema.validators import validator_for
from referencing import Registry, Resource
from referencing.exceptions import CannotDetermineSpecification, Unresolvable
from referencing.jsonschema import specification_with


class InvalidToolCall(ValueError):
    """A model-produced call failed parsing or authorization/schema checks."""


def _reject_json(_value):
    raise InvalidToolCall("Invalid tool call JSON.")


def _object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            _reject_json(None)
        result[key] = value
    return result


def _float(value):
    result = float(value)
    if not math.isfinite(result):
        _reject_json(None)
    return result


def _json_value(value):
    """Exclude non-JSON Python values and unpaired Unicode surrogates."""
    if value is None or type(value) in (bool, int):
        return True
    if type(value) is float:
        return math.isfinite(value)
    if type(value) is str:
        return not any(0xD800 <= ord(char) <= 0xDFFF for char in value)
    if type(value) is list:
        return all(_json_value(item) for item in value)
    if type(value) is dict:
        return all(
            type(key) is str and _json_value(key) and _json_value(item)
            for key, item in value.items()
        )
    return False


def _no_retrieval(uri):
    # Defense in depth: even a validator resolution path missed by preflight
    # cannot fetch a remote resource or open a local file.
    raise Unresolvable(ref=uri)


def _validator_class(schema, default=Draft202012Validator):
    cls = (
        validator_for(schema, default=None)
        if isinstance(schema, dict) and "$schema" in schema
        else default
    )
    if cls is None:
        raise ValueError("Invalid tool declarations.")
    return cls


def _compile(schema):
    cls = _validator_class(schema)
    cls.check_schema(schema)
    dialect = cls.META_SCHEMA.get("$id", cls.META_SCHEMA.get("id"))
    specification = specification_with(dialect)
    root = Resource.from_contents(schema, default_specification=specification)
    registry = Registry(retrieve=_no_retrieval)
    resolver = registry.resolver_with_root(root)
    visited = set()

    def check(resource, scope, default_cls, *, referenced=False):
        contents = resource.contents
        if id(contents) in visited:
            return
        visited.add(id(contents))
        local_cls = _validator_class(contents, default_cls)
        # The root metaschema already validates ordinary child schemas.
        # A reference can also target an otherwise opaque value (e.g. const).
        if referenced or local_cls is not default_cls:
            local_cls.check_schema(contents)
        if isinstance(contents, dict):
            for keyword in ("$ref", "$dynamicRef", "$recursiveRef"):
                if keyword not in contents:
                    continue
                ref = contents[keyword]
                if not isinstance(ref, str) or (ref and not ref.startswith("#")):
                    raise ValueError("Invalid tool declarations.")
                resolved = scope.lookup(ref)
                target = Resource.from_contents(
                    resolved.contents,
                    default_specification=specification_with(
                        local_cls.META_SCHEMA.get("$id", local_cls.META_SCHEMA.get("id"))
                    ),
                )
                check(target, resolved.resolver, local_cls, referenced=True)
        for child in resource.subresources():
            check(child, scope.in_subresource(child), local_cls)

    check(root, resolver, cls)
    return cls(schema, registry=registry)


class ToolSchemas:
    """Compile unwrapped Strata function declarations before any generation.

    Construction failures are plain ValueError, never InvalidToolCall: callers
    must reject the request rather than retry model generation. Construct after
    any deferred tool expansion, not after a model has already generated a call.
    """

    def __init__(self, tools):
        self._validators = {}
        if tools is None:
            return
        try:
            if type(tools) is not list or not _json_value(tools):
                raise ValueError("Invalid tool declarations.")
            for tool in tools:
                if type(tool) is not dict:
                    raise ValueError("Invalid tool declarations.")
                name = tool.get("name")
                if type(name) is not str or not name or name in self._validators:
                    raise ValueError("Invalid tool declarations.")
                schema = tool.get("parameters", {"type": "object", "maxProperties": 0})
                self._validators[name] = _compile(schema)
        except (
            SchemaError,
            CannotDetermineSpecification,
            Unresolvable,
            ValueError,
            TypeError,
            RecursionError,
        ):
            # Never expose declarations, schemas, argument data or resolver URLs.
            raise ValueError("Invalid tool declarations.") from None

    def __bool__(self):
        return bool(self._validators)

    def parse(self, raw: str):
        """Decode one complete JSON value, without normalization or repair."""
        try:
            if type(raw) is not str:
                _reject_json(None)
            value = json.loads(
                raw,
                object_pairs_hook=_object,
                parse_constant=_reject_json,
                parse_float=_float,
            )
            if not _json_value(value):
                _reject_json(None)
            return value
        except (ValueError, RecursionError, UnicodeError):
            raise InvalidToolCall("Invalid tool call JSON.") from None

    def validate(self, name: str, arguments: object) -> None:
        """Authorize an exact tool name and validate a decoded JSON object."""
        try:
            if type(name) is not str or type(arguments) is not dict or not _json_value(arguments):
                raise InvalidToolCall("Invalid tool call.")
            validator = self._validators.get(name)
            if validator is None:
                raise InvalidToolCall("Invalid tool call.")
            validator.validate(arguments)
        except (ValidationError, Unresolvable, RecursionError):
            raise InvalidToolCall("Invalid tool call.") from None
