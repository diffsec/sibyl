#pragma once

#include <algorithm>
#include <array>
#include <cmath>
#include <cstdint>
#include <cstring>
#include <fstream>
#include <limits>
#include <random>
#include <string>
#include <string_view>
#include <vector>

namespace ncxtool {

// Incremental, strict UTF-8 JSON object grammar. Every candidate is checked on
// a small value copy; a rejected candidate never mutates the live parser.
struct Json {
    enum Phase : uint8_t { Root, KeyOrEnd, Key, Colon, Value, ElemOrEnd, Elem,
        ObjectAfter, ArrayAfter, String, Escape, Hex, LowSlash, LowU,
        Number, Literal, Done };
    enum Num : uint8_t { Sign, Zero, Digits, Dot, Fraction, Exp, ExpSign, ExpDigits };
    static constexpr size_t max_depth = 128;
    std::array<uint8_t, max_depth> stack{};
    uint16_t depth = 0, hex = 0;
    Phase phase = Root;
    uint8_t sub = 0, digits = 0, utf_left = 0, utf_lo = 0x80, utf_hi = 0xbf;
    bool key = false, low = false;

    static bool ws(unsigned char b) { return b == ' ' || b == '\t' || b == '\n' || b == '\r'; }
    static bool digit(unsigned char b) { return b >= '0' && b <= '9'; }
    bool complete() const { return phase == Done; }
    void after() { phase = !depth ? Done : stack[depth - 1] == '{' ? ObjectAfter : ArrayAfter; }
    bool open(unsigned char b) {
        if (depth == max_depth) return false;
        stack[depth++] = b;
        phase = b == '{' ? KeyOrEnd : ElemOrEnd;
        return true;
    }
    bool value(unsigned char b) {
        if (b == '{' || b == '[') return open(b);
        if (b == '"') { key = false; phase = String; return true; }
        if (b == '-' || digit(b)) {
            phase = Number; sub = b == '-' ? Sign : b == '0' ? Zero : Digits;
            return true;
        }
        if (b == 't' || b == 'f' || b == 'n') {
            phase = Literal; sub = b == 't' ? 0 : b == 'f' ? 1 : 2; digits = 1;
            return true;
        }
        return false;
    }
    bool byte(unsigned char b) {
        switch (phase) {
        case String:
            if (utf_left) {
                if (b < utf_lo || b > utf_hi) return false;
                --utf_left; utf_lo = 0x80; utf_hi = 0xbf; return true;
            }
            if (b == '"') { if (key) phase = Colon; else after(); return true; }
            if (b == '\\') { phase = Escape; return true; }
            if (b < 0x20) return false;
            if (b < 0x80) return true;
            if (b >= 0xc2 && b <= 0xdf) utf_left = 1;
            else if (b >= 0xe0 && b <= 0xef) {
                utf_left = 2;
                if (b == 0xe0) utf_lo = 0xa0;
                if (b == 0xed) utf_hi = 0x9f;
            } else if (b >= 0xf0 && b <= 0xf4) {
                utf_left = 3;
                if (b == 0xf0) utf_lo = 0x90;
                if (b == 0xf4) utf_hi = 0x8f;
            } else return false;
            return true;
        case Escape:
            if (b == 'u') { hex = 0; digits = 0; low = false; phase = Hex; return true; }
            if (b == '"' || b == '\\' || b == '/' || b == 'b' || b == 'f' || b == 'n' || b == 'r' || b == 't') {
                phase = String; return true;
            }
            return false;
        case LowSlash: if (b != '\\') return false; phase = LowU; return true;
        case LowU:
            if (b != 'u') return false;
            hex = 0; digits = 0; low = true; phase = Hex; return true;
        case Hex: {
            unsigned h;
            if (digit(b)) h = b - '0';
            else if (b >= 'a' && b <= 'f') h = b - 'a' + 10;
            else if (b >= 'A' && b <= 'F') h = b - 'A' + 10;
            else return false;
            hex = uint16_t((hex << 4) | h);
            ++digits;
            const unsigned shift = (4 - digits) * 4;
            const unsigned minimum = unsigned(hex) << shift;
            const unsigned maximum = minimum | ((1u << shift) - 1);
            if (low ? maximum < 0xdc00 || minimum > 0xdfff :
                      minimum >= 0xdc00 && maximum <= 0xdfff) return false;
            if (digits != 4) return true;
            if (low) {
                if (hex < 0xdc00 || hex > 0xdfff) return false;
                low = false; phase = String;
            } else if (hex >= 0xd800 && hex <= 0xdbff) phase = LowSlash;
            else if (hex >= 0xdc00 && hex <= 0xdfff) return false;
            else phase = String;
            return true;
        }
        case Number:
            switch (sub) {
            case Sign:
                if (!digit(b)) return false;
                sub = b == '0' ? Zero : Digits; return true;
            case Zero:
                if (digit(b)) return false;
                if (b == '.') { sub = Dot; return true; }
                if (b == 'e' || b == 'E') { sub = Exp; return true; }
                break;
            case Digits:
                if (digit(b)) return true;
                if (b == '.') { sub = Dot; return true; }
                if (b == 'e' || b == 'E') { sub = Exp; return true; }
                break;
            case Dot:
                if (!digit(b)) return false;
                sub = Fraction; return true;
            case Fraction:
                if (digit(b)) return true;
                if (b == 'e' || b == 'E') { sub = Exp; return true; }
                break;
            case Exp:
                if (b == '+' || b == '-') { sub = ExpSign; return true; }
                if (!digit(b)) return false;
                sub = ExpDigits; return true;
            case ExpSign:
                if (!digit(b)) return false;
                sub = ExpDigits; return true;
            case ExpDigits: if (digit(b)) return true; break;
            default: return false;
            }
            after(); return byte(b);
        case Literal: {
            constexpr const char* literals[] = {"true", "false", "null"};
            const char* s = literals[sub];
            if (b != static_cast<unsigned char>(s[digits])) return false;
            if (!s[++digits]) after();
            return true;
        }
        default: break;
        }
        if (ws(b)) return true;
        switch (phase) {
        case Root: return b == '{' && open(b);
        case KeyOrEnd:
            if (b == '}') { --depth; after(); return true; }
            [[fallthrough]];
        case Key:
            if (b != '"') return false;
            key = true; phase = String; return true;
        case Colon:
            if (b != ':') return false;
            phase = Value; return true;
        case Value: return value(b);
        case ElemOrEnd:
            if (b == ']') { --depth; after(); return true; }
            [[fallthrough]];
        case Elem: return value(b);
        case ObjectAfter:
            if (b == '}') { --depth; after(); return true; }
            if (b == ',') { phase = Key; return true; }
            return false;
        case ArrayAfter:
            if (b == ']') { --depth; after(); return true; }
            if (b == ',') { phase = Elem; return true; }
            return false;
        default: return false;
        }
    }
    bool bytes(std::string_view s) {
        for (unsigned char b : s) if (!byte(b)) return false;
        return true;
    }
};

// The launcher decodes HF's byte-to-Unicode BPE into this binary vocabulary.
// Reserved token slots are empty; native code never treats printed special
// token names as text. This avoids a second tokenizer implementation.
class Vocabulary {
    std::vector<std::string> tokens_;
    std::vector<int> after_ids_;
    uint32_t special_ = 0;
    static bool u32(std::istream& in, uint32_t& v) {
        unsigned char b[4];
        if (!in.read(reinterpret_cast<char*>(b), 4)) return false;
        v = uint32_t(b[0]) | uint32_t(b[1]) << 8 | uint32_t(b[2]) << 16 | uint32_t(b[3]) << 24;
        return true;
    }
public:
    bool load(const char* path, size_t expected) {
        tokens_.clear(); after_ids_.clear(); special_ = 0;
        if (!path || !*path) return false;
        std::ifstream in(path, std::ios::binary);
        char magic[8]; uint32_t count, special;
        if (!in.read(magic, 8) || std::memcmp(magic, "NCXTV1\0\0", 8) ||
            !u32(in, count) || count != expected || count < 256 + 36 || count > 2000000 ||
            !u32(in, special) || special < 36 || special > count - 256) return false;
        std::vector<std::string> tokens(count);
        std::vector<int> after_ids{2, 9};
        std::array<bool, 256> bytes{};
        size_t total = 0;
        for (uint32_t i = 0; i < count; ++i) {
            uint32_t n;
            if (!u32(in, n) || n > 1024 * 1024 || (i < special && n) ||
                total + n > 256 * 1024 * 1024) return false;
            total += n;
            tokens[i].resize(n);
            if (n && !in.read(tokens[i].data(), n)) return false;
            if (n == 1) bytes[static_cast<unsigned char>(tokens[i][0])] = true;
            if (n && std::all_of(tokens[i].begin(), tokens[i].end(), Json::ws)) after_ids.push_back(int(i));
        }
        if (in.peek() != std::char_traits<char>::eof() ||
            !std::all_of(bytes.begin(), bytes.end(), [](bool b) { return b; })) return false;
        tokens_ = std::move(tokens); after_ids_ = std::move(after_ids); special_ = special;
        return true;
    }
    bool ready() const { return !tokens_.empty(); }
    bool text(int id) const {
        return id >= int(special_) && size_t(id) < tokens_.size() && !tokens_[size_t(id)].empty();
    }
    std::string_view bytes(int id) const { return tokens_[size_t(id)]; }
    const std::vector<int>& after_ids() const { return after_ids_; }
};

struct Decoder {
    enum Phase : uint8_t { Off, Prose, Name, Arguments, After };
    Phase phase = Off;
    bool thinking = false;
    uint16_t name_bytes = 0;
    Json json;

    bool reset(int mode, int last_prompt_token) {
        *this = Decoder{};
        if (mode < 0 || mode > 3) return false;
        if (!mode) return true;
        phase = mode == 2 ? Name : mode == 3 ? Arguments : Prose;
        thinking = mode == 1 && last_prompt_token == 34;
        return (mode != 2 || last_prompt_token == 9) && (mode != 3 || last_prompt_token == 32);
    }
    bool enabled() const { return phase != Off; }
    bool restricted() const { return phase == Name || phase == Arguments || phase == After; }
    bool step(const Vocabulary& vocab, int id) {
        if (phase == Off) return true;
        if (phase == Prose) {
            if (id == 34) thinking = true;
            else if (id == 35) thinking = false;
            else if (id == 9 && !thinking) { phase = Name; name_bytes = 0; }
            else if (id == 32 && !thinking) return false;
            return true;
        }
        if (phase == Name) {
            if (id == 32) {
                if (!name_bytes) return false;
                phase = Arguments; json = Json{}; return true;
            }
            if (!vocab.text(id)) return false;
            const auto s = vocab.bytes(id);
            if (name_bytes + s.size() > 256) return false;
            for (unsigned char b : s) {
                if (!((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
                      Json::digit(b) || b == '_' || b == '-' || b == '.' || b == ':')) return false;
            }
            name_bytes += uint16_t(s.size()); return true;
        }
        if (phase == After) {
            if (id == 2) return true;
            if (id == 9) { phase = Name; name_bytes = 0; return true; }
            if (!vocab.text(id)) return false;
            for (unsigned char b : vocab.bytes(id)) if (!Json::ws(b)) return false;
            return true;
        }
        if (!vocab.text(id) || !json.bytes(vocab.bytes(id))) return false;
        if (json.complete()) phase = After;
        return true;
    }
    bool allows(const Vocabulary& vocab, int id) const {
        if (phase == Off) return true;
        if (phase == Prose) return thinking || id != 32;
        Decoder copy = *this;
        return copy.step(vocab, id);
    }
};

// Exact top-N *legal* candidates, not top-N followed by a lossy mask. Build a
// logit heap once and inspect grammar only for candidates actually considered.
// Scratch is reused across both slots; each slot owns only its grammar state.
struct Sampler {
    std::vector<int> heap;
    std::array<int, 512> ids{};
    std::array<double, 512> probabilities{};
    int pick(const std::vector<float>& logits, const Decoder& decoder, const Vocabulary& vocab,
             float temp, float top_p, float min_p, int top_k, std::mt19937_64& rng) {
        heap.clear();
        if (decoder.phase == Decoder::After) {
            heap.reserve(vocab.after_ids().size());
            for (int id : vocab.after_ids()) if (std::isfinite(logits[size_t(id)])) heap.push_back(id);
        } else {
            heap.reserve(logits.size());
            for (size_t i = 0; i < logits.size(); ++i) if (std::isfinite(logits[i])) heap.push_back(int(i));
        }
        const auto less = [&](int a, int b) {
            return logits[size_t(a)] != logits[size_t(b)] ? logits[size_t(a)] < logits[size_t(b)] : a > b;
        };
        std::make_heap(heap.begin(), heap.end(), less);
        const int cap = temp <= 0 ? 1 : top_k > 0 ? std::min(512, top_k) : 512;
        int n = 0;
        while (!heap.empty() && n < cap) {
            std::pop_heap(heap.begin(), heap.end(), less);
            const int id = heap.back(); heap.pop_back();
            if (decoder.allows(vocab, id)) ids[size_t(n++)] = id;
        }
        if (!n) return -1;
        if (temp <= 0) return ids[0];
        const double maximum = logits[size_t(ids[0])];
        double sum = 0;
        for (int i = 0; i < n; ++i) {
            probabilities[size_t(i)] = std::exp((double(logits[size_t(ids[size_t(i)])]) - maximum) / temp);
            sum += probabilities[size_t(i)];
        }
        int keep = n;
        if (min_p > 0) for (int i = 1; i < n; ++i) {
            if (probabilities[size_t(i)] < min_p * probabilities[0]) { keep = i; break; }
        }
        if (top_p < 1) {
            double cumulative = 0;
            for (int i = 0; i < keep; ++i) {
                cumulative += probabilities[size_t(i)];
                if (cumulative >= top_p * sum) { keep = i + 1; break; }
            }
        }
        double total = 0;
        for (int i = 0; i < keep; ++i) total += probabilities[size_t(i)];
        const double draw = std::uniform_real_distribution<double>(0, total)(rng);
        double cumulative = 0;
        for (int i = 0; i < keep; ++i) {
            cumulative += probabilities[size_t(i)];
            if (draw < cumulative) return ids[size_t(i)];
        }
        return ids[size_t(keep - 1)];
    }
};

} // namespace ncxtool
