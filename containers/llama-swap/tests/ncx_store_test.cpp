#include "../ncx_store.hpp"

#include <cassert>
#include <filesystem>
#include <fstream>
#include <iostream>
#include <sys/wait.h>

namespace fs = std::filesystem;
using ncxdisk::State;
using ncxdisk::Store;

namespace {
struct Directory {
    std::string path;
    Directory() {
        char name[] = "/tmp/ncx-store-test-XXXXXX";
        const char* made = ::mkdtemp(name);
        assert(made);
        path = made;
    }
    ~Directory() { fs::remove_all(path); }
};
State state(std::vector<int> tokens, size_t bytes_per_token = 7, size_t recurrent = 11) {
    State result;
    result.tokens = std::move(tokens);
    result.recurrent.resize(recurrent);
    result.kv.resize(result.tokens.size() * bytes_per_token);
    for (size_t i = 0; i < result.recurrent.size(); ++i) result.recurrent[i] = static_cast<uint8_t>(i * 19 + 3);
    for (size_t i = 0; i < result.kv.size(); ++i) result.kv[i] = static_cast<uint8_t>(i * 31 + 7);
    return result;
}
bool equal(const State& a, const State& b) {
    return a.tokens == b.tokens && a.recurrent == b.recurrent && a.kv == b.kv;
}
std::vector<fs::path> snapshots(const std::string& directory) {
    std::vector<fs::path> result;
    for (const auto& file : fs::directory_iterator(directory)) {
        if (file.path().extension() == ".ncx") result.push_back(file.path());
    }
    return result;
}
fs::path checkpoint(const std::string& directory, size_t count) {
    const std::string marker = "-" + std::to_string(count) + "-";
    for (const auto& path : snapshots(directory)) {
        if (path.filename().string().find(marker, 66) != std::string::npos) return path;
    }
    assert(false);
    return {};
}
void flip(const fs::path& path, std::streamoff offset) {
    std::fstream file(path, std::ios::in | std::ios::out | std::ios::binary);
    assert(file);
    file.seekg(offset);
    char value = 0;
    file.read(&value, 1);
    assert(file.gcount() == 1);
    value ^= 0x40;
    file.seekp(offset);
    file.write(&value, 1);
    assert(file);
}
void must_miss(Store& store, const std::vector<int>& prompt, size_t minimum = 0) {
    State output = state({-1});
    const State before = output;
    assert(!store.restore(prompt, minimum, output));
    assert(equal(output, before));
}
void prefixes_and_identity() {
    Directory dir;
    Store store(dir.path, "model:weights:layout:adapter", 7, 11, 16);
    const State short_state = state({12, 24});
    const State long_state = state({12, 24, 36, 48});
    const State unrelated = state({12, 25, 36});
    assert(store.save(short_state));
    assert(store.save(long_state));
    assert(store.save(unrelated));
    State output;
    assert(store.restore({12, 24, 36, 48, 60}, 0, output));
    assert(equal(output, long_state));
    assert(store.restore({12, 24, 36, 48}, 0, output));
    assert(equal(output, short_state)); // An entire prompt is not a usable checkpoint.
    assert(store.restore({12, 25, 36, 49}, 0, output));
    assert(equal(output, unrelated));
    assert(store.restore({12, 24, 999}, 0, output));
    assert(equal(output, short_state));
    must_miss(store, {12, 24, 36, 48, 60}, 4);
    must_miss(store, {12, 24, 36, 48}, 2);
    must_miss(store, {12, 240, 36, 48, 60});
    must_miss(store, {});
    must_miss(store, {12});
    must_miss(store, {12, 24, 36}, std::numeric_limits<size_t>::max());
    Store stale(dir.path, "other-weights", 7, 11, 16);
    must_miss(stale, {12, 24, 36, 48, 60});
    Store wrong_kv(dir.path, "model:weights:layout:adapter", 8, 11, 16);
    must_miss(wrong_kv, {12, 24, 36, 48, 60});
    Store wrong_recurrent(dir.path, "model:weights:layout:adapter", 7, 12, 16);
    must_miss(wrong_recurrent, {12, 24, 36, 48, 60});
    Store wrong_context(dir.path, "model:weights:layout:adapter", 7, 11, 17);
    must_miss(wrong_context, {12, 24, 36, 48, 60});
    Store reopened(dir.path, "model:weights:layout:adapter", 7, 11, 16);
    assert(reopened.restore({12, 24, 36, 48, 60}, 2, output));
    assert(equal(output, long_state));
}
void tampering_and_truncation() {
    Directory dir;
    Store store(dir.path, "identity", 7, 11, 16);
    const State shorter = state({1, 2});
    const State longer = state({1, 2, 3, 4});
    assert(store.save(shorter));
    const std::vector<int> prompt {1, 2, 3, 4, 5};
    for (const std::streamoff offset : {std::streamoff(0), std::streamoff(8), std::streamoff(40),
                                      std::streamoff(48), std::streamoff(56), std::streamoff(64),
                                      std::streamoff(72), std::streamoff(84), std::streamoff(96),
                                      std::streamoff(112), std::streamoff(128), std::streamoff(155)}) {
        assert(store.save(longer));
        flip(checkpoint(dir.path, 4), offset);
        State output;
        assert(store.restore(prompt, 0, output)); // Corrupt longest falls back to an authenticated checkpoint.
        assert(equal(output, shorter));
        must_miss(store, prompt, 2);
    }
    assert(store.save(longer));
    flip(checkpoint(dir.path, 4), static_cast<std::streamoff>(fs::file_size(checkpoint(dir.path, 4)) - 1));
    must_miss(store, prompt, 2);
    for (const uintmax_t length : {uintmax_t(0), uintmax_t(7), uintmax_t(95), uintmax_t(96), uintmax_t(127), uintmax_t(182)}) {
        assert(store.save(longer));
        fs::resize_file(checkpoint(dir.path, 4), length);
        must_miss(store, prompt, 2);
    }
    assert(store.save(longer));
    {
        std::ofstream append(checkpoint(dir.path, 4), std::ios::app | std::ios::binary);
        append.put('x');
    }
    must_miss(store, prompt, 2);
    // Relabeling an authenticated file as a different token prefix is not a hit.
    assert(store.save(longer));
    const fs::path old_path = checkpoint(dir.path, 4);
    const State other = state({1, 2, 33, 44});
    assert(store.save(other));
    fs::path other_path;
    for (const auto& path : snapshots(dir.path)) {
        if (path != old_path && path.filename().string().find("-4-", 66) != std::string::npos) other_path = path;
    }
    assert(!other_path.empty());
    fs::copy_file(old_path, other_path, fs::copy_options::overwrite_existing);
    must_miss(store, {1, 2, 33, 44, 5}, 2);
}
void quota_and_duplicates() {
    Directory dir;
    // Each checkpoint is 128 header/tags + 8 tokens + 11 recurrent + 14 KV = 161 bytes.
    Store store(dir.path, "identity", 7, 11, 32, 322);
    const State first = state({1, 2});
    const State second = state({3, 4});
    const State third = state({5, 6});
    assert(store.save(first));
    assert(store.save(second));
    assert(store.save(first)); // A duplicate replaces itself, not the other conversation.
    State output;
    assert(store.restore({3, 4, 5}, 0, output));
    assert(equal(output, second));
    assert(snapshots(dir.path).size() == 2);
    assert(store.save(third));
    uintmax_t total = 0;
    for (const auto& path : snapshots(dir.path)) total += fs::file_size(path);
    assert(total <= 322);
    assert(snapshots(dir.path).size() == 2);
    assert(store.restore({5, 6, 7}, 0, output));
    assert(equal(output, third));
    const State too_big = state(std::vector<int>(20, 99));
    assert(!store.save(too_big));
    assert(store.restore({5, 6, 7}, 0, output));
    Store tiny(dir.path + "/tiny", "identity", 7, 11, 16, 160);
    assert(!tiny.save(first));
    must_miss(tiny, {1, 2, 3});
}
void validation_and_permissions() {
    Directory dir;
    Store store(dir.path + "/cache", "identity", 7, 11, 4);
    assert(store.save(state({-1, std::numeric_limits<int>::min(), std::numeric_limits<int>::max()})));
    State output;
    assert(store.restore({-1, std::numeric_limits<int>::min(), std::numeric_limits<int>::max(), 0}, 0, output));
    State malformed = state({1, 2});
    malformed.kv.pop_back();
    assert(!store.save(malformed));
    malformed = state({1, 2});
    malformed.recurrent.push_back(0);
    assert(!store.save(malformed));
    assert(!store.save(state({})));
    assert(!store.save(state({1, 2, 3, 4, 5})));
    for (const auto& entry : fs::directory_iterator(dir.path + "/cache")) {
        struct stat st {};
        assert(::lstat(entry.path().c_str(), &st) == 0);
        assert((st.st_mode & 077) == 0);
        assert(entry.path().filename().string().compare(0, 5, ".tmp-") != 0);
    }
    fs::create_directory(dir.path + "/public");
    assert(::chmod((dir.path + "/public").c_str(), 0755) == 0);
    Store public_store(dir.path + "/public", "identity", 7, 11, 4);
    assert(!public_store.save(state({1, 2})));
    must_miss(public_store, {1, 2, 3});
    fs::create_directory_symlink(dir.path + "/cache", dir.path + "/alias");
    Store linked(dir.path + "/alias", "identity", 7, 11, 4);
    assert(!linked.save(state({1, 2})));
    Store missing(dir.path + "/missing-parent/cache", "identity", 7, 11, 4);
    assert(!missing.save(state({1, 2})));
    Store overflow(dir.path + "/overflow", "identity", std::numeric_limits<size_t>::max(), 11, 4);
    assert(!overflow.save(state({1, 2})));
    Store no_context(dir.path + "/none", "identity", 7, 11, 0);
    assert(!no_context.save(state({1, 2})));
    Store empty_payload(dir.path + "/empty", "identity", 0, 0, 4);
    assert(empty_payload.save(state({1, 2}, 0, 0)));
    assert(empty_payload.restore({1, 2, 3}, 0, output));
    assert(equal(output, state({1, 2}, 0, 0)));
}
void unsafe_files_and_key_failure() {
    Directory dir;
    const std::string cache = dir.path + "/cache";
    {
        Store store(cache, "identity", 7, 11, 16);
        assert(store.save(state({1, 2})));
        const fs::path path = checkpoint(cache, 2);
        fs::rename(path, dir.path + "/outside");
        fs::create_symlink(dir.path + "/outside", path);
        must_miss(store, {1, 2, 3});
        assert(store.save(state({1, 2}))); // Atomic rename replaces the link, never its target.
        assert(fs::is_regular_file(path) && !fs::is_symlink(path));
        fs::create_hard_link(path, dir.path + "/hardlink");
        must_miss(store, {1, 2, 3});
        fs::remove(dir.path + "/hardlink");
        assert(::chmod(path.c_str(), 0644) == 0);
        must_miss(store, {1, 2, 3});
        assert(store.save(state({1, 2})));
    }
    const fs::path key = cache + "/.key";
    fs::resize_file(key, 31);
    Store truncated_key(cache, "identity", 7, 11, 16);
    must_miss(truncated_key, {1, 2, 3});
    assert(!truncated_key.save(state({1, 2})));
    fs::remove(key);
    fs::create_symlink(dir.path + "/outside", key);
    Store linked_key(cache, "identity", 7, 11, 16);
    must_miss(linked_key, {1, 2, 3});
    assert(!linked_key.save(state({1, 2})));
    fs::remove(key);
    Store replaced_key(cache, "identity", 7, 11, 16);
    must_miss(replaced_key, {1, 2, 3}); // Losing the old install key must never expose plaintext.
    assert(replaced_key.save(state({1, 2})));
    State output;
    assert(replaced_key.restore({1, 2, 3}, 0, output));
}
void interrupted_publication_and_io_failures() {
    Directory dir;
    const std::string cache = dir.path + "/cache";
    Store store(cache, "identity", 7, 11, 16);
    assert(store.save(state({1, 2})));
    const fs::path path = checkpoint(cache, 2);
    fs::remove(path);
    assert(::mkfifo(path.c_str(), 0600) == 0);
    must_miss(store, {1, 2, 3}); // Malformed special files must not block open().
    fs::remove(path);
    {
        std::ofstream incomplete(cache + "/.tmp-interrupted");
        incomplete << "incomplete encrypted checkpoint";
    }
    must_miss(store, {1, 2, 3}); // Unpublished temporary contents are never candidates.
    Store recovered(cache, "identity", 7, 11, 16);
    assert(!fs::exists(cache + "/.tmp-interrupted"));
    assert(recovered.save(state({1, 2})));
    assert(::chmod(cache.c_str(), 0500) == 0);
    if (::geteuid() != 0) assert(!recovered.save(state({3, 4})));
    State output;
    assert(recovered.restore({1, 2, 3}, 0, output));
    assert(equal(output, state({1, 2})));
    assert(::chmod(cache.c_str(), 0700) == 0);
    fs::remove_all(cache);
    assert(!recovered.save(state({3, 4})));
    must_miss(recovered, {1, 2, 3});
    assert(::mkdir(cache.c_str(), 0700) == 0);
    assert(::mkfifo((cache + "/.key").c_str(), 0600) == 0);
    Store fifo_key(cache, "identity", 7, 11, 16);
    assert(!fifo_key.save(state({1, 2})));
    must_miss(fifo_key, {1, 2, 3});
    fs::remove(cache + "/.key");
    fs::create_directory(cache + "/.lock-directory");
    fs::rename(cache + "/.lock", cache + "/.lock-old");
    fs::rename(cache + "/.lock-directory", cache + "/.lock");
    Store broken_lock(cache, "identity", 7, 11, 16);
    assert(!broken_lock.save(state({1, 2})));
    must_miss(broken_lock, {1, 2, 3});
}
void chunk_boundaries_and_processes() {
    Directory dir;
    Store large(dir.path + "/large", "identity", (1U << 19) + 1, (1U << 20) + 3, 8);
    const State original = state({1, 2, 3}, (1U << 19) + 1, (1U << 20) + 3);
    assert(large.save(original));
    State output;
    assert(large.restore({1, 2, 3, 4}, 0, output));
    assert(equal(output, original));
    const std::string shared = dir.path + "/shared";
    constexpr int children = 3;
    pid_t pids[children] {};
    for (int child = 0; child < children; ++child) {
        pids[child] = ::fork();
        assert(pids[child] >= 0);
        if (pids[child] == 0) {
            Store store(shared, "identity", 7, 11, 16, 4096);
            for (int i = 0; i < 4; ++i) {
                const State saved = state({child, i});
                State restored;
                if (!store.save(saved) || !store.restore({child, i, 100}, 0, restored) || !equal(saved, restored)) ::_exit(1);
            }
            ::_exit(0);
        }
    }
    for (pid_t pid : pids) {
        int status = 0;
        assert(::waitpid(pid, &status, 0) == pid);
        assert(WIFEXITED(status) && WEXITSTATUS(status) == 0);
    }
    Store store(shared, "identity", 7, 11, 16, 4096);
    for (int child = 0; child < children; ++child) {
        for (int i = 0; i < 4; ++i) {
            assert(store.restore({child, i, 100}, 0, output));
            assert(equal(output, state({child, i})));
        }
    }
}
} // namespace

int main() {
    prefixes_and_identity();
    tampering_and_truncation();
    quota_and_duplicates();
    validation_and_permissions();
    unsafe_files_and_key_failure();
    interrupted_publication_and_io_failures();
    chunk_boundaries_and_processes();
    std::cout << "ncx_store: all edge tests passed\n";
}
