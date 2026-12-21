#include "../ncx_tool_json.hpp"

#include <cassert>
#include <filesystem>
#include <fstream>
#include <iostream>
#include <iterator>
#include <unistd.h>

using namespace ncxtool;

namespace {
constexpr int special = 1000, count = 2048;
constexpr int object = 1256, second = 1257, trailing = 1258, string_head = 1259;
constexpr int string_tail = 1260, unicode_head = 1261, unicode_tail = 1262;
int token(unsigned char b) { return special + b; }
struct Fixture {
    std::filesystem::path path;
    Vocabulary vocab;
    std::vector<std::string> entries = std::vector<std::string>(count);
    static void u32(std::ostream& out, uint32_t n) {
        for (unsigned i = 0; i < 4; ++i) out.put(char(n >> (8 * i)));
    }
    Fixture() {
        char dir[] = "/tmp/ncx-tool-json-XXXXXX";
        const char* made = ::mkdtemp(dir);
        assert(made);
        path = std::filesystem::path(made) / "vocab.bin";
        for (int i = 0; i < 256; ++i) entries[special + i] = std::string(1, char(i));
        entries[object] = "{}";
        entries[second] = " {\"n\":1}";
        entries[trailing] = "{} guessed";
        entries[string_head] = "{\"s\":\"";
        entries[string_tail] = "\"}";
        entries[unicode_head] = std::string("{\"s\":\"") + char(0xf0) + char(0x9f);
        entries[unicode_tail] = std::string(1, char(0x98)) + char(0x80) + "\"}";
        for (int i = 1300; i < count; ++i) entries[i] = "x";
        save();
        assert(vocab.load(path.c_str(), count));
    }
    ~Fixture() { std::filesystem::remove_all(path.parent_path()); }
    void save() {
        std::ofstream out(path, std::ios::binary | std::ios::trunc);
        out.write("NCXTV1\0\0", 8); u32(out, count); u32(out, special);
        for (const auto& s : entries) { u32(out, uint32_t(s.size())); out.write(s.data(), s.size()); }
        assert(out);
    }
};
bool parses(const std::string& text) {
    Json p;
    return p.bytes(text) && p.complete();
}
void strict_json() {
    const std::vector<std::string> valid = {
        "{}", " \n{\"n\":-0.25e+12,\"b\":[true,false,null,{},[]]}\t",
        "{\"s\":\"\\\"\\\\\\/\\b\\f\\n\\r\\t\\u0000\\uD83D\\uDE00\"}",
        "{\"a\":\"\xc2\xa2\xe2\x82\xac\xf0\x9f\x98\x80\"}",
        "{\"nested\":{\"array\":[[],{},[0,1,2.0,3e-4]]}}"
    };
    for (const auto& text : valid) {
        assert(parses(text));
        // Every token boundary, including within UTF-8, escapes and numbers.
        for (size_t split = 0; split <= text.size(); ++split) {
            Json p;
            assert(p.bytes(std::string_view(text).substr(0, split)));
            assert(p.bytes(std::string_view(text).substr(split)));
            assert(p.complete());
        }
    }
    const std::vector<std::string> invalid = {
        "[]", "null", "{x:1}", "{\"a\":}", "{\"a\":1,}", "{\"a\":[1,]}",
        "{\"a\":01}", "{\"a\":-.1}", "{\"a\":1.}", "{\"a\":1e}", "{\"a\":+1}",
        "{\"a\":NaN}", "{\"a\":Infinity}", "{\"a\":True}", "{\"a\":truefalse}",
        "{\"a\":\"\\x20\"}", "{\"a\":\"\\uDC00\"}", "{\"a\":\"\\uD800x\"}",
        "{\"a\":\"\\uD800\\u0000\"}", "{\"a\":\"\\uD800\\uD800\"}",
        "{}{}", "{} suffix", "{\"a\":\"\n\"}",
        std::string("{\"a\":\"") + char(0) + "\"}",
        "{\"a\":\"\xc0\x80\"}", "{\"a\":\"\xed\xa0\x80\"}",
        "{\"a\":\"\xf4\x90\x80\x80\"}", "{\"a\":\"\x80\"}",
        "{\"a\":\"\xe2\x82\"}", "{\"a\":\"unterminated}", "{\"a\":false"
    };
    for (const auto& text : invalid) assert(!parses(text));
    Json low;
    assert(low.bytes("{\"a\":\"\\uD800\\u"));
    assert(!low.byte('0')); // No doomed partial low-surrogate prefixes.
    Json isolated;
    assert(isolated.bytes("{\"a\":\"\\uD"));
    assert(!isolated.byte('C'));
    const std::string deep = "{\"a\":" + std::string(127, '[') + "0" + std::string(127, ']') + "}";
    assert(parses(deep));
    assert(!parses("{\"a\":" + std::string(128, '[') + "0" + std::string(128, ']') + "}"));
}
void feed(Decoder& d, const Vocabulary& v, const std::string& text) {
    for (unsigned char b : text) assert(d.step(v, token(b)));
}
void envelope(Fixture& f) {
    Decoder d;
    assert(d.reset(1, 4));
    feed(d, f.vocab, "ordinary prose");
    assert(!d.allows(f.vocab, 32));
    assert(d.step(f.vocab, 34));
    assert(d.step(f.vocab, 9)); // Mentioning tools inside think is not a call.
    assert(d.phase == Decoder::Prose && d.thinking);
    assert(d.step(f.vocab, 35));
    assert(d.step(f.vocab, 9));
    assert(!d.allows(f.vocab, 32)); // Empty names cannot become calls.
    assert(!d.allows(f.vocab, 2));
    feed(d, f.vocab, "functions.read_file");
    assert(!d.allows(f.vocab, token(' ')));
    assert(d.step(f.vocab, 32));
    assert(!d.allows(f.vocab, 2));
    assert(!d.allows(f.vocab, 9));
    assert(!d.allows(f.vocab, token('[')));
    assert(!d.allows(f.vocab, trailing)); // Reject entire multi-byte token atomically.
    assert(d.phase == Decoder::Arguments && d.json.phase == Json::Root);
    assert(d.step(f.vocab, string_head));
    assert(!d.allows(f.vocab, 2));
    assert(!d.allows(f.vocab, 9));
    feed(d, f.vocab, "literal [TOOL_CALLS] and [ARGS]");
    assert(d.step(f.vocab, string_tail));
    assert(d.phase == Decoder::After);
    assert(d.allows(f.vocab, 2));
    assert(!d.allows(f.vocab, object));
    assert(!d.allows(f.vocab, 34));
    feed(d, f.vocab, " \n");
    assert(d.step(f.vocab, 9)); // Parallel calls restart name + JSON state.
    feed(d, f.vocab, "second");
    assert(d.step(f.vocab, 32));
    assert(d.step(f.vocab, unicode_head));
    assert(!d.allows(f.vocab, string_tail));
    assert(d.step(f.vocab, unicode_tail));
    assert(d.step(f.vocab, 2));

    assert(d.reset(1, 34) && d.thinking);
    assert(d.step(f.vocab, 9) && d.phase == Decoder::Prose);
    assert(d.reset(2, 9) && d.phase == Decoder::Name && !d.thinking);
    feed(d, f.vocab, "forced");
    assert(d.step(f.vocab, 32));
    assert(d.step(f.vocab, object));
    assert(d.reset(3, 32) && d.phase == Decoder::Arguments);
    assert(d.step(f.vocab, object));
    assert(!d.reset(2, 4));
    assert(!d.reset(3, 9));
    assert(!d.reset(4, 32));
    assert(d.reset(0, 32) && !d.enabled());
    assert(d.step(f.vocab, 2) && d.step(f.vocab, 32));

    Decoder slots[2];
    assert(slots[0].reset(3, 32) && slots[1].reset(2, 9));
    assert(slots[0].step(f.vocab, string_head));
    feed(slots[1], f.vocab, "another");
    assert(slots[1].step(f.vocab, 32));
    assert(slots[1].step(f.vocab, object));
    assert(!slots[0].allows(f.vocab, 2) && slots[1].allows(f.vocab, 2));
    // Cancelled/truncated grammar never leaks into a reused slot.
    assert(slots[0].reset(1, 4));
    feed(slots[0], f.vocab, "new request");
    assert(slots[0].step(f.vocab, 9));
    feed(slots[0], f.vocab, "new_call");
    assert(slots[0].step(f.vocab, 32));
    assert(slots[0].step(f.vocab, object));
}
void sampling(Fixture& f) {
    Decoder d;
    assert(d.reset(3, 32));
    Sampler sampler;
    std::mt19937_64 rng(42);
    std::vector<float> logits(count, -std::numeric_limits<float>::infinity());
    for (int i = 1300; i < count; ++i) logits[i] = float(10000 + i);
    logits[2] = 1e9f; logits[9] = 1e8f; logits[32] = 1e7f;
    logits[trailing] = 1e6f;
    logits[object] = 0; logits[second] = -1;
    assert(sampler.pick(logits, d, f.vocab, 0, 1, 0, 0, rng) == object);
    assert(sampler.pick(logits, d, f.vocab, 1, 1, 0, 1, rng) == object);
    for (int i = 0; i < 32; ++i) {
        assert(sampler.pick(logits, d, f.vocab, 1, .5f, 0, 0, rng) == object);
        assert(sampler.pick(logits, d, f.vocab, 1, 1, .8f, 0, rng) == object);
    }
    bool saw_first = false, saw_second = false;
    for (int i = 0; i < 64; ++i) {
        const int id = sampler.pick(logits, d, f.vocab, 1, 1, 0, 0, rng);
        assert(id == object || id == second);
        saw_first |= id == object; saw_second |= id == second;
    }
    assert(saw_first && saw_second);
    logits[object] = logits[second] = -std::numeric_limits<float>::infinity();
    logits[token('{')] = std::numeric_limits<float>::quiet_NaN();
    assert(sampler.pick(logits, d, f.vocab, 0, 1, 0, 0, rng) == -1);
    assert(sampler.pick(logits, d, f.vocab, 1, 1, 0, 0, rng) == -1);
    assert(d.step(f.vocab, object));
    assert(sampler.pick(logits, d, f.vocab, 0, 1, 0, 0, rng) == 2);
    // The completed-call candidate index includes whitespace and the next
    // call marker, but never permits another object without its envelope.
    logits[token(' ')] = 2e9f; logits[object] = 3e9f;
    assert(sampler.pick(logits, d, f.vocab, 0, 1, 0, 0, rng) == token(' '));
    assert(sampler.pick(logits, d, f.vocab, 1, 1, 0, 1, rng) == token(' '));
    logits[token(' ')] = -std::numeric_limits<float>::infinity();
    logits[2] = -std::numeric_limits<float>::infinity();
    assert(sampler.pick(logits, d, f.vocab, 1, 1, 0, 0, rng) == 9);
    logits[9] = -std::numeric_limits<float>::infinity();
    assert(sampler.pick(logits, d, f.vocab, 1, 1, 0, 0, rng) == -1);
}
void vocabulary_failures(Fixture& f) {
    Vocabulary v;
    assert(!v.load(nullptr, count));
    assert(!v.load(f.path.c_str(), count + 1));
    auto mutate = [&](size_t offset, char b) {
        std::fstream file(f.path, std::ios::in | std::ios::out | std::ios::binary);
        file.seekp(std::streamoff(offset)); file.put(b); assert(file);
    };
    mutate(0, 'X'); assert(!v.load(f.path.c_str(), count)); f.save();
    mutate(8, 1); assert(!v.load(f.path.c_str(), count)); f.save();
    f.entries[2] = "</s>"; f.save(); assert(!v.load(f.path.c_str(), count)); f.entries[2].clear();
    f.entries[token(0xff)].clear(); f.save(); assert(!v.load(f.path.c_str(), count));
    f.entries[token(0xff)] = std::string(1, char(0xff)); f.save();
    std::filesystem::resize_file(f.path, std::filesystem::file_size(f.path) - 1);
    assert(!v.load(f.path.c_str(), count)); f.save();
    { std::ofstream out(f.path, std::ios::binary | std::ios::app); out.put('x'); }
    assert(!v.load(f.path.c_str(), count)); f.save();
    assert(v.load(f.path.c_str(), count));
}
} // namespace

int main() {
    strict_json();
    Fixture fixture;
    envelope(fixture);
    sampling(fixture);
    vocabulary_failures(fixture);
    std::cout << "ncx tool JSON CPU tests passed\n";
}
