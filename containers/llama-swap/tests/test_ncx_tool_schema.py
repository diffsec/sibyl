import importlib.util
import json
from pathlib import Path
import unittest
from unittest.mock import patch


MODULE_PATH = Path(__file__).resolve().parents[1] / "ncx_tool_schema.py"
SPEC = importlib.util.spec_from_file_location("ncx_tool_schema", MODULE_PATH)
MODULE = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(MODULE)
InvalidToolCall = MODULE.InvalidToolCall
ToolSchemas = MODULE.ToolSchemas


def declared(schema):
    return ToolSchemas([{"name": "lookup", "parameters": schema}])


class JsonParsingTests(unittest.TestCase):
    def setUp(self):
        self.tools = ToolSchemas(None)

    def test_preserves_decoded_values_and_supports_native_array_root(self):
        raw = r' [{"name":"lookup","arguments":{"text":"  café\n\\x  ","n":1234567890123456789012345678901234567890,"flag":false,"nil":null,"fraction":-1.25e2,"unicode":"\ud83d\ude00"}}] '
        decoded = self.tools.parse(raw)
        self.assertEqual(decoded, json.loads(raw))
        self.assertEqual(json.loads(json.dumps(decoded)), decoded)
        self.assertEqual(decoded[0]["arguments"]["text"], "  café\n\\x  ")
        self.assertEqual(decoded[0]["arguments"]["n"], 1234567890123456789012345678901234567890)

    def test_accepts_every_json_root_without_unwrapping_or_repair(self):
        for raw in ['{}', '[]', 'null', 'true', '12', '1.5', '"{\\"x\\":1}"']:
            with self.subTest(raw=raw):
                self.assertEqual(self.tools.parse(raw), json.loads(raw))

    def test_rejects_duplicate_keys_at_every_depth(self):
        for raw in ['{"x":1,"x":2}', '[{"x":{"a":1,"a":2}}]', r'{"x":1,"\u0078":2}']:
            with self.subTest(raw=raw), self.assertRaisesRegex(InvalidToolCall, r'^Invalid tool call JSON\.$'):
                self.tools.parse(raw)

    def test_rejects_nonfinite_numbers_including_overflow(self):
        for token in ['NaN', 'Infinity', '-Infinity', '1e400', '-1e400']:
            for raw in [token, '{"nested":[' + token + ']}']:
                with self.subTest(raw=raw), self.assertRaises(InvalidToolCall):
                    self.tools.parse(raw)

    def test_rejects_malformed_json_without_repair(self):
        for raw in ['', '{"x":1,}', '{x:1}', "{'x':1}", '```json\n{}\n```', '{} trailing', '{} {}', '\ufeff{}', '"line\nfeed"', '{"x":', b'{}', None]:
            with self.subTest(raw=raw), self.assertRaisesRegex(InvalidToolCall, r'^Invalid tool call JSON\.$'):
                self.tools.parse(raw)

    def test_rejects_unpaired_surrogates_in_keys_and_values(self):
        for raw in [r'"\ud800"', r'{"\udfff":0}', r'[{"x":"\ud800a"}]', '"\ud800"']:
            with self.subTest(raw=repr(raw)), self.assertRaises(InvalidToolCall):
                self.tools.parse(raw)


class SchemaValidationTests(unittest.TestCase):
    def test_exact_authorization_and_no_tools(self):
        for tools in [None, []]:
            with self.subTest(tools=tools), self.assertRaises(InvalidToolCall):
                ToolSchemas(tools).validate("lookup", {})
        tools = declared({})
        tools.validate("lookup", {})
        for name in ['Lookup', 'lookup ', 'other', None, []]:
            with self.subTest(name=name), self.assertRaisesRegex(InvalidToolCall, r'^Invalid tool call\.$'):
                tools.validate(name, {})

    def test_omitted_parameters_only_allow_empty_object(self):
        tools = ToolSchemas([{"name": "lookup"}])
        tools.validate("lookup", {})
        with self.assertRaises(InvalidToolCall):
            tools.validate("lookup", {"unexpected": 1})
        declared({}).validate("lookup", {"explicit_open_schema": True})

    def test_rejects_non_object_arguments_without_decoding_strings(self):
        for arguments in ['{}', [], None, 1, True]:
            with self.subTest(arguments=arguments), self.assertRaises(InvalidToolCall):
                declared({}).validate("lookup", arguments)

    def test_rejects_non_json_python_arguments(self):
        cycle = {}
        cycle["self"] = cycle
        for arguments in [{"x": float('nan')}, {"x": float('inf')}, {1: "value"}, {"x": (1, 2)}, {"x": "\ud800"}, cycle]:
            with self.subTest(kind=type(arguments)), self.assertRaises(InvalidToolCall):
                declared({}).validate("lookup", arguments)

    def test_nested_types_required_enum_and_closed_properties(self):
        tools = declared({
            "type": "object",
            "required": ["items"],
            "additionalProperties": False,
            "properties": {
                "items": {
                    "type": "array", "minItems": 1,
                    "items": {
                        "type": "object", "required": ["id", "mode"],
                        "additionalProperties": False,
                        "properties": {"id": {"type": "integer", "minimum": 1}, "mode": {"enum": ["read", "write"]}},
                    },
                },
            },
        })
        tools.validate("lookup", {"items": [{"id": 2, "mode": "read"}]})
        for arguments in [
            {}, {"items": []}, {"items": "wrong"},
            {"items": [{"id": "2", "mode": "read"}]},
            {"items": [{"id": True, "mode": "read"}]},
            {"items": [{"id": 0, "mode": "read"}]},
            {"items": [{"id": 2, "mode": "other"}]},
            {"items": [{"id": 2}]},
            {"items": [{"id": 2, "mode": "read", "extra": None}]},
            {"items": [{"id": 2, "mode": "read"}], "extra": None},
        ]:
            with self.subTest(arguments=arguments), self.assertRaises(InvalidToolCall):
                tools.validate("lookup", arguments)

    def test_composition_constraints_and_no_defaults_or_coercion(self):
        tools = declared({
            "type": "object", "required": ["text", "value"],
            "properties": {
                "text": {"type": "string", "pattern": "^[a-z]+$", "minLength": 2, "maxLength": 4},
                "value": {"oneOf": [{"type": "integer", "minimum": 3}, {"const": "auto"}]},
                "defaulted": {"type": "integer", "default": 7},
            },
        })
        arguments = {"text": "abc", "value": "auto"}
        tools.validate("lookup", arguments)
        self.assertEqual(arguments, {"text": "abc", "value": "auto"})
        for arguments in [{"text": "ABC", "value": 3}, {"text": "a", "value": 3}, {"text": "abcde", "value": 3}, {"text": "abc", "value": "3"}, {"text": "abc", "value": 2}]:
            with self.subTest(arguments=arguments), self.assertRaises(InvalidToolCall):
                tools.validate("lookup", arguments)

    def test_boolean_schemas(self):
        declared(True).validate("lookup", {})
        with self.assertRaises(InvalidToolCall):
            declared(False).validate("lookup", {})

    def test_local_pointer_references_and_recursion(self):
        tools = declared({
            "$defs": {"node": {
                "type": "object", "required": ["value"], "additionalProperties": False,
                "properties": {"value": {"type": "integer"}, "next": {"$ref": "#/$defs/node"}},
            }},
            "$ref": "#/$defs/node",
        })
        tools.validate("lookup", {"value": 1, "next": {"value": 2}})
        with self.assertRaises(InvalidToolCall):
            tools.validate("lookup", {"value": 1, "next": {"value": "2"}})

    def test_local_anchors_and_dynamic_references(self):
        for reference, anchor in [("$ref", "$anchor"), ("$dynamicRef", "$dynamicAnchor")]:
            with self.subTest(reference=reference):
                tools = declared({"$defs": {"item": {anchor: "item", "type": "integer"}}, "properties": {"x": {reference: "#item"}}})
                tools.validate("lookup", {"x": 1})
                with self.assertRaises(InvalidToolCall):
                    tools.validate("lookup", {"x": "1"})

    def test_explicit_draft_seven_uses_that_drafts_keywords(self):
        tools = declared({"$schema": "http://json-schema.org/draft-07/schema#", "definitions": {"n": {"type": "integer"}}, "properties": {"x": {"$ref": "#/definitions/n"}}})
        tools.validate("lookup", {"x": 2})
        with self.assertRaises(InvalidToolCall):
            tools.validate("lookup", {"x": "2"})

    def test_ref_shaped_instance_data_is_not_a_reference(self):
        tools = declared({"properties": {"x": {"const": {"$ref": "https://example.invalid/private"}}}})
        tools.validate("lookup", {"x": {"$ref": "https://example.invalid/private"}})


class DeclarationTests(unittest.TestCase):
    def assert_bad_declaration(self, tools):
        with self.assertRaises(ValueError) as raised:
            ToolSchemas(tools)
        self.assertNotIsInstance(raised.exception, InvalidToolCall)
        self.assertEqual(str(raised.exception), "Invalid tool declarations.")

    def test_malformed_declarations_fail_before_generation(self):
        for tools in [{}, (), [None], [{}], [{"name": ""}], [{"name": 3}], [{"name": "\ud800"}], [{"name": "lookup"}, {"name": "lookup"}], [{"type": "function", "function": {"name": "lookup"}}]]:
            with self.subTest(tools=tools):
                self.assert_bad_declaration(tools)

    def test_malformed_schemas_are_not_retryable_tool_calls(self):
        for schema in [None, [], 1, "object", {"type": "invalid"}, {"required": "x"}, {"properties": {"x": {"type": 3}}}, {"pattern": "["}, {"multipleOf": 0}, {"minimum": float('nan')}, {"$schema": "https://example.invalid/custom"}, {"$defs": {"bad": {"type": "invalid"}}}]:
            with self.subTest(schema=schema):
                self.assert_bad_declaration([{"name": "lookup", "parameters": schema}])

    def test_rejects_external_refs_without_network_or_file_access(self):
        with patch("urllib.request.urlopen", side_effect=AssertionError("network lookup")), patch("builtins.open", side_effect=AssertionError("file lookup")):
            for keyword in ["$ref", "$dynamicRef", "$recursiveRef"]:
                for ref in ["https://example.invalid/private", "http://127.0.0.1/private", "file:///etc/passwd", "/etc/passwd", "relative.json#/$defs/item"]:
                    with self.subTest(keyword=keyword, ref=ref):
                        self.assert_bad_declaration([{"name": "lookup", "parameters": {"properties": {"unused": {keyword: ref}}}}])

    def test_unresolved_and_non_schema_local_targets_fail_eagerly(self):
        for schema in [
            {"properties": {"unused": {"$ref": "#/$defs/missing"}}},
            {"$ref": "#missing"},
            {"$ref": "#/description", "description": "not a schema"},
            {"$ref": 2},
            {"$defs": {"unused": {"$ref": "https://example.invalid/private"}}},
            {"$ref": "#/const", "const": {"$ref": "https://example.invalid/private"}},
        ]:
            with self.subTest(schema=schema):
                self.assert_bad_declaration([{"name": "lookup", "parameters": schema}])


if __name__ == "__main__":
    unittest.main()
