#pragma once

#include <openssl/crypto.h>
#include <openssl/evp.h>
#include <openssl/rand.h>

#include <algorithm>
#include <array>
#include <cerrno>
#include <cstdint>
#include <cstring>
#include <dirent.h>
#include <fcntl.h>
#include <limits>
#include <memory>
#include <string>
#include <sys/file.h>
#include <sys/stat.h>
#include <unistd.h>
#include <utility>
#include <vector>

namespace ncxdisk {

struct State {
    std::vector<int> tokens;
    std::vector<uint8_t> recurrent;
    std::vector<uint8_t> kv;
};

// The parent directory must exist. Any initialization or I/O failure disables
// the operation, not inference. Calls on one instance must be serialized.
class Store {
    static constexpr size_t header_size = 96;
    static constexpr size_t tag_size = 16;
    static constexpr size_t chunk_size = 1U << 20;
    using Digest = std::array<uint8_t, 32>;
    using Header = std::array<uint8_t, header_size>;
    using Cipher = std::unique_ptr<EVP_CIPHER_CTX, decltype(&EVP_CIPHER_CTX_free)>;
    using Hash = std::unique_ptr<EVP_MD_CTX, decltype(&EVP_MD_CTX_free)>;

    struct File {
        int fd = -1;
        explicit File(int value = -1) : fd(value) {}
        ~File() { if (fd >= 0) ::close(fd); }
        File(const File&) = delete;
        File& operator=(const File&) = delete;
    };
    struct Lock {
        File file;
        bool held = false;
        explicit Lock(int directory) : file(::openat(directory, ".lock", O_RDWR | O_CREAT | O_CLOEXEC | O_NOFOLLOW, 0600)) {
            struct stat st {};
            if (file.fd < 0 || ::fstat(file.fd, &st) != 0 || !private_file(st)) return;
            int result;
            do { result = ::flock(file.fd, LOCK_EX); } while (result < 0 && errno == EINTR);
            held = result == 0;
        }
        ~Lock() { if (held) ::flock(file.fd, LOCK_UN); }
    };
    struct Temporary {
        int directory;
        std::string name;
        File file;
        bool published = false;
        Temporary(int dir, std::string path, int fd) : directory(dir), name(std::move(path)), file(fd) {}
        ~Temporary() { if (!published) ::unlinkat(directory, name.c_str(), 0); }
    };
    struct Entry {
        std::string name;
        uint64_t bytes;
        int64_t seconds;
        int64_t nanos;
    };

    int directory_ = -1;
    Digest key_ {};
    Digest identity_ {};
    std::string prefix_;
    size_t bytes_per_token_;
    size_t recurrent_bytes_;
    int max_context_;
    uint64_t quota_;
    bool ready_ = false;

    static bool private_file(const struct stat& st) {
        return S_ISREG(st.st_mode) && st.st_uid == ::geteuid() &&
               (st.st_mode & 077) == 0 && st.st_nlink == 1;
    }
    static void put64(uint8_t* p, uint64_t value) {
        for (unsigned i = 0; i < 8; ++i) p[i] = static_cast<uint8_t>(value >> (8 * i));
    }
    static uint64_t get64(const uint8_t* p) {
        uint64_t value = 0;
        for (unsigned i = 0; i < 8; ++i) value |= uint64_t(p[i]) << (8 * i);
        return value;
    }
    static std::array<uint8_t, 4> token_bytes(int value) {
        uint32_t v = static_cast<uint32_t>(value);
        return {static_cast<uint8_t>(v), static_cast<uint8_t>(v >> 8),
                static_cast<uint8_t>(v >> 16), static_cast<uint8_t>(v >> 24)};
    }
    static std::string hex(const uint8_t* p, size_t length) {
        static constexpr char digits[] = "0123456789abcdef";
        std::string result(length * 2, '0');
        for (size_t i = 0; i < length; ++i) {
            result[2 * i] = digits[p[i] >> 4];
            result[2 * i + 1] = digits[p[i] & 15];
        }
        return result;
    }
    static bool read_all(int fd, uint8_t* data, size_t size) {
        while (size != 0) {
            const size_t amount = std::min(size, chunk_size);
            ssize_t got = ::read(fd, data, amount);
            if (got < 0 && errno == EINTR) continue;
            if (got <= 0) return false;
            data += got;
            size -= static_cast<size_t>(got);
        }
        return true;
    }
    static bool write_all(int fd, const uint8_t* data, size_t size) {
        while (size != 0) {
            const size_t amount = std::min(size, chunk_size);
            ssize_t sent = ::write(fd, data, amount);
            if (sent < 0 && errno == EINTR) continue;
            if (sent <= 0) return false;
            data += sent;
            size -= static_cast<size_t>(sent);
        }
        return true;
    }
    static bool sync_file(int fd) {
        int result;
        do { result = ::fsync(fd); } while (result < 0 && errno == EINTR);
        return result == 0;
    }
    static bool snapshot_name(const std::string& name) {
        return name.size() > 6 && name.compare(0, 2, "s-") == 0 &&
               name.compare(name.size() - 4, 4, ".ncx") == 0;
    }
    bool names(std::vector<std::string>& result, bool include_temporary = false) const {
        int fd = ::openat(directory_, ".", O_RDONLY | O_DIRECTORY | O_CLOEXEC);
        if (fd < 0) return false;
        DIR* dir = ::fdopendir(fd);
        if (!dir) { ::close(fd); return false; }
        // Ensure allocation failures still close the directory stream.
        auto close_dir = [](DIR* stream) { ::closedir(stream); };
        std::unique_ptr<DIR, decltype(close_dir)> guard(dir, close_dir);
        for (;;) {
            errno = 0;
            dirent* entry = ::readdir(dir);
            if (!entry) return errno == 0;
            if (snapshot_name(entry->d_name) ||
                (include_temporary && std::strncmp(entry->d_name, ".tmp-", 5) == 0)) result.emplace_back(entry->d_name);
        }
    }
    bool remove_temporary() const {
        std::vector<std::string> paths;
        if (!names(paths, true)) return false;
        for (const auto& path : paths) {
            if (path.compare(0, 5, ".tmp-") == 0 &&
                ::unlinkat(directory_, path.c_str(), 0) != 0 && errno != ENOENT) return false;
        }
        return true;
    }
    bool layout(size_t count, uint64_t& kv, uint64_t& total) const {
        if (count == 0 || max_context_ <= 0 || count > static_cast<size_t>(max_context_)) return false;
        const uint64_t limit = std::numeric_limits<uint64_t>::max();
        if (bytes_per_token_ != 0 && count > limit / bytes_per_token_) return false;
        kv = uint64_t(count) * bytes_per_token_;
        const uint64_t metadata = uint64_t(count) * 4;
        const uint64_t overhead = header_size + 2 * tag_size + metadata;
        if (recurrent_bytes_ > limit - overhead || kv > limit - overhead - recurrent_bytes_) return false;
        total = overhead + recurrent_bytes_ + kv;
        return kv <= std::numeric_limits<size_t>::max() &&
               total <= static_cast<uint64_t>(std::numeric_limits<off_t>::max());
    }
    bool hash_start(Hash& hash) const {
        return hash && EVP_DigestInit_ex(hash.get(), EVP_sha256(), nullptr) == 1 &&
               EVP_DigestUpdate(hash.get(), identity_.data(), identity_.size()) == 1;
    }
    static bool hash_token(Hash& hash, int token) {
        const auto bytes = token_bytes(token);
        return EVP_DigestUpdate(hash.get(), bytes.data(), bytes.size()) == 1;
    }
    static bool hash_copy(const Hash& hash, Digest& digest) {
        Hash copy(EVP_MD_CTX_new(), EVP_MD_CTX_free);
        unsigned length = 0;
        return copy && EVP_MD_CTX_copy_ex(copy.get(), hash.get()) == 1 &&
               EVP_DigestFinal_ex(copy.get(), digest.data(), &length) == 1 && length == digest.size();
    }
    std::string filename(size_t count, const Digest& digest) const {
        return prefix_ + std::to_string(count) + "-" + hex(digest.data(), digest.size()) + ".ncx";
    }
    bool token_digest(const std::vector<int>& tokens, Digest& digest) const {
        Hash hash(EVP_MD_CTX_new(), EVP_MD_CTX_free);
        if (!hash_start(hash)) return false;
        for (int token : tokens) if (!hash_token(hash, token)) return false;
        return hash_copy(hash, digest);
    }
    bool header_valid(const Header& header, size_t count, const struct stat& st) const {
        uint64_t kv = 0, total = 0;
        return layout(count, kv, total) &&
               std::memcmp(header.data(), "NCXDSK01", 8) == 0 &&
               CRYPTO_memcmp(header.data() + 8, identity_.data(), identity_.size()) == 0 &&
               get64(header.data() + 40) == count && get64(header.data() + 48) == bytes_per_token_ &&
               get64(header.data() + 56) == recurrent_bytes_ && get64(header.data() + 64) == kv &&
               st.st_size >= 0 && static_cast<uint64_t>(st.st_size) == total;
    }
    bool cipher_start(Cipher& cipher, bool encrypt, const Header& header, size_t nonce_offset) const {
        if (!cipher) return false;
        int ignored = 0;
        if (encrypt) {
            return EVP_EncryptInit_ex(cipher.get(), EVP_aes_256_gcm(), nullptr, key_.data(), header.data() + nonce_offset) == 1 &&
                   EVP_EncryptUpdate(cipher.get(), nullptr, &ignored, header.data(), header.size()) == 1;
        }
        return EVP_DecryptInit_ex(cipher.get(), EVP_aes_256_gcm(), nullptr, key_.data(), header.data() + nonce_offset) == 1 &&
               EVP_DecryptUpdate(cipher.get(), nullptr, &ignored, header.data(), header.size()) == 1;
    }
    static bool encrypt_bytes(Cipher& cipher, int fd, const uint8_t* bytes, size_t length, std::vector<uint8_t>& buffer) {
        while (length != 0) {
            const int amount = static_cast<int>(std::min(length, chunk_size));
            int produced = 0;
            if (EVP_EncryptUpdate(cipher.get(), buffer.data(), &produced, bytes, amount) != 1 ||
                produced != amount || !write_all(fd, buffer.data(), static_cast<size_t>(produced))) return false;
            bytes += amount;
            length -= static_cast<size_t>(amount);
        }
        return true;
    }
    static bool encrypt_finish(Cipher& cipher, int fd) {
        std::array<uint8_t, tag_size> tag {};
        std::array<uint8_t, EVP_MAX_BLOCK_LENGTH> tail {};
        int produced = 0;
        return EVP_EncryptFinal_ex(cipher.get(), tail.data(), &produced) == 1 && produced == 0 &&
               EVP_CIPHER_CTX_ctrl(cipher.get(), EVP_CTRL_GCM_GET_TAG, tag.size(), tag.data()) == 1 &&
               write_all(fd, tag.data(), tag.size());
    }
    static bool decrypt_bytes(Cipher& cipher, int fd, uint8_t* output, size_t length) {
        // GCM supports in-place updates; plaintext stays private until final authentication.
        while (length != 0) {
            const int amount = static_cast<int>(std::min(length, chunk_size));
            int produced = 0;
            if (!read_all(fd, output, static_cast<size_t>(amount)) ||
                EVP_DecryptUpdate(cipher.get(), output, &produced, output, amount) != 1 || produced != amount) return false;
            output += amount;
            length -= static_cast<size_t>(amount);
        }
        return true;
    }
    static bool decrypt_finish(Cipher& cipher, int fd) {
        std::array<uint8_t, tag_size> tag {};
        std::array<uint8_t, EVP_MAX_BLOCK_LENGTH> tail {};
        int produced = 0;
        return read_all(fd, tag.data(), tag.size()) &&
               EVP_CIPHER_CTX_ctrl(cipher.get(), EVP_CTRL_GCM_SET_TAG, tag.size(), tag.data()) == 1 &&
               EVP_DecryptFinal_ex(cipher.get(), tail.data(), &produced) == 1 && produced == 0;
    }
    bool load(const std::string& name, size_t count, const std::vector<int>& prompt, State& out) const {
        File file(::openat(directory_, name.c_str(), O_RDONLY | O_NONBLOCK | O_CLOEXEC | O_NOFOLLOW));
        struct stat st {};
        Header header {};
        if (file.fd < 0 || ::fstat(file.fd, &st) != 0 || !private_file(st) ||
            !read_all(file.fd, header.data(), header.size()) || !header_valid(header, count, st)) return false;
        std::vector<uint8_t> tokens(count * 4);
        Cipher metadata(EVP_CIPHER_CTX_new(), EVP_CIPHER_CTX_free);
        if (!cipher_start(metadata, false, header, 72) ||
            !decrypt_bytes(metadata, file.fd, tokens.data(), tokens.size()) || !decrypt_finish(metadata, file.fd)) return false;
        for (size_t i = 0; i < count; ++i) {
            const auto expected = token_bytes(prompt[i]);
            if (std::memcmp(tokens.data() + i * 4, expected.data(), expected.size()) != 0) return false;
        }
        State candidate;
        candidate.recurrent.resize(recurrent_bytes_);
        candidate.kv.resize(static_cast<size_t>(get64(header.data() + 64)));
        Cipher body(EVP_CIPHER_CTX_new(), EVP_CIPHER_CTX_free);
        if (!cipher_start(body, false, header, 84) ||
            !decrypt_bytes(body, file.fd, candidate.recurrent.data(), candidate.recurrent.size()) ||
            !decrypt_bytes(body, file.fd, candidate.kv.data(), candidate.kv.size()) || !decrypt_finish(body, file.fd)) return false;
        candidate.tokens.assign(prompt.begin(), prompt.begin() + count);
        out = std::move(candidate);
        return true;
    }
    bool make_room(const std::string& destination, uint64_t required) const {
        if (required > quota_) return false;
        std::vector<std::string> paths;
        if (!names(paths)) return false;
        std::vector<Entry> entries;
        uint64_t used = 0;
        for (const auto& path : paths) {
            struct stat st {};
            if (::fstatat(directory_, path.c_str(), &st, AT_SYMLINK_NOFOLLOW) != 0) {
                if (errno == ENOENT) continue;
                return false;
            }
            if (!S_ISREG(st.st_mode) || st.st_size < 0 || path == destination) continue;
            const uint64_t bytes = static_cast<uint64_t>(st.st_size);
            if (bytes > std::numeric_limits<uint64_t>::max() - used) return false;
            used += bytes;
#ifdef __APPLE__
            entries.push_back({path, bytes, st.st_mtimespec.tv_sec, st.st_mtimespec.tv_nsec});
#else
            entries.push_back({path, bytes, st.st_mtim.tv_sec, st.st_mtim.tv_nsec});
#endif
        }
        if (used <= quota_ - required) return true;
        std::sort(entries.begin(), entries.end(), [](const Entry& a, const Entry& b) {
            if (a.seconds != b.seconds) return a.seconds < b.seconds;
            if (a.nanos != b.nanos) return a.nanos < b.nanos;
            return a.name < b.name;
        });
        for (const auto& entry : entries) {
            if (::unlinkat(directory_, entry.name.c_str(), 0) != 0 && errno != ENOENT) return false;
            used -= entry.bytes;
            if (used <= quota_ - required) return true;
        }
        return false;
    }
    bool initialize_key() {
        File file(::openat(directory_, ".key", O_RDONLY | O_NONBLOCK | O_CLOEXEC | O_NOFOLLOW));
        if (file.fd >= 0) {
            struct stat st {};
            return ::fstat(file.fd, &st) == 0 && private_file(st) && st.st_size == static_cast<off_t>(key_.size()) &&
                   read_all(file.fd, key_.data(), key_.size());
        }
        if (errno != ENOENT || RAND_priv_bytes(key_.data(), key_.size()) != 1) return false;
        std::array<uint8_t, 16> random {};
        if (RAND_bytes(random.data(), random.size()) != 1) return false;
        std::string name = ".tmp-" + hex(random.data(), random.size());
        int fd = ::openat(directory_, name.c_str(), O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC | O_NOFOLLOW, 0600);
        if (fd < 0) return false;
        Temporary temporary(directory_, std::move(name), fd);
        if (!write_all(fd, key_.data(), key_.size()) || !sync_file(fd) ||
            ::renameat(directory_, temporary.name.c_str(), directory_, ".key") != 0) return false;
        temporary.published = true;
        return sync_file(directory_);
    }
    bool save_locked(const State& state) {
        uint64_t kv = 0, total = 0;
        if (!layout(state.tokens.size(), kv, total) || total > quota_ ||
            state.recurrent.size() != recurrent_bytes_ || state.kv.size() != kv) return false;
        if (!remove_temporary()) return false;
        Digest digest {};
        if (!token_digest(state.tokens, digest)) return false;
        const std::string destination = filename(state.tokens.size(), digest);
        Header header {};
        std::memcpy(header.data(), "NCXDSK01", 8);
        std::memcpy(header.data() + 8, identity_.data(), identity_.size());
        put64(header.data() + 40, state.tokens.size());
        put64(header.data() + 48, bytes_per_token_);
        put64(header.data() + 56, recurrent_bytes_);
        put64(header.data() + 64, kv);
        if (RAND_bytes(header.data() + 72, 24) != 1) return false;
        std::string temporary_name = ".tmp-" + hex(header.data() + 72, 24);
        int fd = ::openat(directory_, temporary_name.c_str(), O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC | O_NOFOLLOW, 0600);
        if (fd < 0) return false;
        Temporary temporary(directory_, std::move(temporary_name), fd);
        // Complete and sync before eviction: a failed write must not discard other conversations.
        if (!write_all(fd, header.data(), header.size())) return false;
        std::vector<uint8_t> buffer(chunk_size);
        std::vector<uint8_t> tokens(state.tokens.size() * 4);
        for (size_t i = 0; i < state.tokens.size(); ++i) {
            const auto bytes = token_bytes(state.tokens[i]);
            std::memcpy(tokens.data() + i * 4, bytes.data(), bytes.size());
        }
        Cipher metadata(EVP_CIPHER_CTX_new(), EVP_CIPHER_CTX_free);
        Cipher body(EVP_CIPHER_CTX_new(), EVP_CIPHER_CTX_free);
        if (!cipher_start(metadata, true, header, 72) ||
            !encrypt_bytes(metadata, fd, tokens.data(), tokens.size(), buffer) || !encrypt_finish(metadata, fd) ||
            !cipher_start(body, true, header, 84) ||
            !encrypt_bytes(body, fd, state.recurrent.data(), state.recurrent.size(), buffer) ||
            !encrypt_bytes(body, fd, state.kv.data(), state.kv.size(), buffer) || !encrypt_finish(body, fd) ||
            !sync_file(fd) || !make_room(destination, total) ||
            ::renameat(directory_, temporary.name.c_str(), directory_, destination.c_str()) != 0) return false;
        temporary.published = true;
        return sync_file(directory_);
    }
    bool restore_locked(const std::vector<int>& prompt, size_t minimum_exclusive, State& out) const {
        if (prompt.size() < 2 || minimum_exclusive >= prompt.size() - 1) return false;
        std::vector<std::string> paths;
        if (!names(paths)) return false;
        struct Candidate { size_t count; std::string name; };
        std::vector<Candidate> candidates;
        for (const auto& path : paths) {
            if (path.compare(0, prefix_.size(), prefix_) != 0) continue;
            const size_t start = prefix_.size();
            const size_t dash = path.find('-', start);
            if (dash == std::string::npos || dash == start || path.size() - dash != 69) continue;
            size_t count = 0;
            bool valid = true;
            for (size_t i = start; i < dash; ++i) {
                unsigned digit = static_cast<unsigned char>(path[i]) - static_cast<unsigned>('0');
                if (digit > 9 || count > (std::numeric_limits<size_t>::max() - digit) / 10) { valid = false; break; }
                count = count * 10 + digit;
            }
            if (valid && count > minimum_exclusive && count < prompt.size() &&
                count <= static_cast<size_t>(max_context_)) candidates.push_back({count, path});
        }
        std::sort(candidates.begin(), candidates.end(), [](const Candidate& a, const Candidate& b) { return a.count < b.count; });
        Hash hash(EVP_MD_CTX_new(), EVP_MD_CTX_free);
        if (!hash_start(hash)) return false;
        size_t hashed = 0;
        size_t previous_count = 0;
        std::string expected;
        std::vector<Candidate> matches;
        for (const auto& candidate : candidates) {
            if (candidate.count != previous_count) {
                for (; hashed < candidate.count; ++hashed) if (!hash_token(hash, prompt[hashed])) return false;
                Digest digest {};
                if (!hash_copy(hash, digest)) return false;
                expected = filename(candidate.count, digest);
                previous_count = candidate.count;
            }
            if (candidate.name == expected) matches.push_back(candidate);
        }
        for (auto i = matches.rbegin(); i != matches.rend(); ++i) {
            if (load(i->name, i->count, prompt, out)) return true;
        }
        return false;
    }

public:
    Store(std::string directory, std::string identity, size_t bytes_per_token,
          size_t recurrent_bytes, int max_context, uint64_t quota = 8ULL << 30)
        : bytes_per_token_(bytes_per_token), recurrent_bytes_(recurrent_bytes),
          max_context_(max_context), quota_(quota) {
        static_assert(sizeof(int) == 4, "NCX token IDs require 32-bit int");
        try {
            if (max_context_ <= 0 || quota_ == 0 || directory.empty()) return;
            // Include layout in the caller's identity so incompatible checkpoints are never candidates.
            Hash hash(EVP_MD_CTX_new(), EVP_MD_CTX_free);
            std::array<uint8_t, 24> dimensions {};
            put64(dimensions.data(), bytes_per_token_);
            put64(dimensions.data() + 8, recurrent_bytes_);
            put64(dimensions.data() + 16, static_cast<uint64_t>(max_context_));
            unsigned length = 0;
            if (!hash || EVP_DigestInit_ex(hash.get(), EVP_sha256(), nullptr) != 1 ||
                EVP_DigestUpdate(hash.get(), identity.data(), identity.size()) != 1 ||
                EVP_DigestUpdate(hash.get(), dimensions.data(), dimensions.size()) != 1 ||
                EVP_DigestFinal_ex(hash.get(), identity_.data(), &length) != 1 || length != identity_.size()) return;
            prefix_ = "s-" + hex(identity_.data(), identity_.size()) + "-";
            if (::mkdir(directory.c_str(), 0700) != 0 && errno != EEXIST) return;
            directory_ = ::open(directory.c_str(), O_RDONLY | O_DIRECTORY | O_CLOEXEC | O_NOFOLLOW);
            struct stat st {};
            if (directory_ < 0 || ::fstat(directory_, &st) != 0 || st.st_uid != ::geteuid() || (st.st_mode & 077) != 0) return;
            Lock lock(directory_);
            ready_ = lock.held && remove_temporary() && initialize_key();
        } catch (...) {
            // Allocation and filesystem failures are cache misses, never inference failures.
        }
    }
    ~Store() {
        OPENSSL_cleanse(key_.data(), key_.size());
        if (directory_ >= 0) ::close(directory_);
    }
    Store(const Store&) = delete;
    Store& operator=(const Store&) = delete;

    bool save(const State& state) {
        if (!ready_) return false;
        try {
            Lock lock(directory_);
            return lock.held && save_locked(state);
        } catch (...) { return false; }
    }
    bool restore(const std::vector<int>& prompt, size_t minimum_exclusive, State& out) {
        if (!ready_) return false;
        try {
            Lock lock(directory_);
            return lock.held && restore_locked(prompt, minimum_exclusive, out);
        } catch (...) { return false; }
    }
};

} // namespace ncxdisk
