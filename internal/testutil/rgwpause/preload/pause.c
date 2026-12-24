/*
 * LD_PRELOAD for a real radosgw: before each request radosgw sends to RADOS,
 * its thread describes the request to the process that listens on the Unix
 * socket $RGW_PAUSE_SOCKET and waits for its answer, one byte. That process
 * decides which request to hold; while it holds one, radosgw's other threads
 * go on, unless they need a lock the held one has: gateway.go names the
 * requests a Squid radosgw sends under such a lock. Every request is one
 * radosgw built, and reaches librados unchanged.
 *
 * No thread waits for good. A request goes on at once when the listener closes
 * its connection or none can be made, and after $RGW_PAUSE_LIMIT seconds when
 * the listener says nothing.
 *
 * The listener answers 'g' to a request it does not hold, and 'r' to one it
 * lets go. Before a request goes on the thread says how its wait ended: 'k'
 * after an 'r', and 'l' at the limit, after which it closes the connection. So
 * a connection that ends without either is a radosgw that died at the request.
 *
 * The two variables are the only configuration, there is no default for
 * either, and a process this one starts does not inherit them: a radosgw is
 * held only when it was started with them itself.
 *
 * It stands before librados's C++ functions by their mangled names. Each takes
 * at most seven integers or pointers, so one C signature passes any of them
 * through: what a function does not take is a register's leftover or a word of
 * its caller's stack, which it ignores.
 * forms_test.go compares the names with those a release's radosgw imports.
 *
 * A request is five netstrings: the form of the call, the pool's name, the
 * namespace, the object, and the operation's steps, each ending in a NUL.
 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <pthread.h>
#include <stdarg.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/time.h>
#include <sys/un.h>
#include <unistd.h>

typedef intptr_t word;
typedef word (*call)(word, word, word, word, word, word, word);

/* The head of libstdc++'s std::string. */
struct string {
	const char *data;
	size_t len;
};

__attribute__((format(printf, 1, 2), noreturn)) static void die(const char *format, ...)
{
	va_list args;
	va_start(args, format);
	fputs("rgwpause: ", stderr);
	vfprintf(stderr, format, args);
	fputc('\n', stderr);
	_exit(1);
}

static const char *socket_path;
static long limit;

/* forget_variable takes name out of what a child inherits. unsetenv would not
 * do: a program may define its own, as bash does. */
static void forget_variable(const char *name)
{
	size_t len = strlen(name);
	char **to = environ;
	if (!to)
		return;
	for (char **from = environ; *from; from++)
		if (strncmp(*from, name, len) || (*from)[len] != '=')
			*to++ = *from;
	*to = NULL;
}

__attribute__((constructor)) static void init(void)
{
	const char *path = secure_getenv("RGW_PAUSE_SOCKET"), *seconds = secure_getenv("RGW_PAUSE_LIMIT");
	if (path) {
		char *end = NULL;
		limit = seconds ? strtol(seconds, &end, 10) : 0;
		if (limit < 1 || limit > 3600 || *end)
			die("RGW_PAUSE_LIMIT is not 1 to 3600 seconds: %s", seconds ? seconds : "unset");
		if (strlen(path) >= sizeof ((struct sockaddr_un *)0)->sun_path)
			die("RGW_PAUSE_SOCKET is too long: %s", path);
		socket_path = strdup(path);
		if (!socket_path)
			die("out of memory");
	}
	forget_variable("RGW_PAUSE_SOCKET");
	forget_variable("RGW_PAUSE_LIMIT");
}

/* next is the function that symbol names without this library. */
static call next(call *cached, const char *symbol)
{
	call f = __atomic_load_n(cached, __ATOMIC_ACQUIRE);
	if (f)
		return f;
	void *p = dlvsym(RTLD_NEXT, symbol, "LIBRADOS_14.2.0");
	if (!p)
		p = dlsym(RTLD_NEXT, symbol);
	if (!p)
		die("no %s to call", symbol);
	memcpy(&f, &p, sizeof f);
	__atomic_store_n(cached, f, __ATOMIC_RELEASE);
	return f;
}

struct buffer {
	char *data;
	size_t len, cap;
};

static void append(struct buffer *b, const void *data, size_t len)
{
	if (b->len + len > b->cap) {
		b->cap = 2 * b->cap + len;
		char *data = realloc(b->data, b->cap);
		if (!data)
			die("out of memory");
		b->data = data;
	}
	if (len)
		memcpy(b->data + b->len, data, len);
	b->len += len;
}

static void append_step(struct buffer *b, const char *step, const char *s1, const char *s2)
{
	append(b, step, strlen(step));
	if (s1) {
		append(b, " ", 1);
		append(b, s1, strlen(s1));
	}
	if (s2) {
		append(b, ".", 1);
		append(b, s2, strlen(s2));
	}
	append(b, "", 1);
}

static void append_field(struct buffer *b, const void *data, size_t len)
{
	char prefix[24];
	append(b, prefix, (size_t)snprintf(prefix, sizeof prefix, "%zu:", len));
	append(b, data, len);
	append(b, ",", 1);
}

/*
 * The steps of each operation being built, by the operation's address. Only
 * the thread that builds an operation uses its entry; the lock is for the
 * lists.
 */
struct operation {
	struct operation *next;
	word address;
	struct buffer steps;
};

static struct operation *operations[4096];
static pthread_mutex_t operations_lock = PTHREAD_MUTEX_INITIALIZER;

static struct operation **find(word address)
{
	struct operation **p = &operations[((uintptr_t)address >> 4) % 4096];
	while (*p && (*p)->address != address)
		p = &(*p)->next;
	return p;
}

/* take removes the entry of address from its list and returns it. */
static struct operation *take(word address)
{
	pthread_mutex_lock(&operations_lock);
	struct operation **p = find(address), *o = *p;
	if (o)
		*p = o->next;
	pthread_mutex_unlock(&operations_lock);
	return o;
}

static void forget(word address)
{
	struct operation *o = socket_path ? take(address) : NULL;
	if (o) {
		free(o->steps.data);
		free(o);
	}
}

static void put(struct operation *o, word address)
{
	pthread_mutex_lock(&operations_lock);
	struct operation **p = find(address);
	o->address = address;
	o->next = *p;
	*p = o;
	pthread_mutex_unlock(&operations_lock);
}

static struct operation *get(word address)
{
	pthread_mutex_lock(&operations_lock);
	struct operation *o = *find(address);
	pthread_mutex_unlock(&operations_lock);
	return o;
}

static void moved(word to, word from)
{
	if (!socket_path || to == from)
		return;
	forget(to);
	struct operation *o = take(from);
	if (o)
		put(o, to);
}

static void add_step(word address, const char *step, const char *s1, const char *s2)
{
	if (!socket_path)
		return;
	struct operation *o = get(address);
	if (!o) {
		o = calloc(1, sizeof *o);
		if (!o)
			die("out of memory");
		put(o, address);
	}
	append_step(&o->steps, step, s1, s2);
}

enum { NONE = 0, GONE = -1 };

/* This thread's connection, as its descriptor plus one. */
static __thread int connection = NONE;
static pthread_key_t connection_key;
static pthread_once_t connection_once = PTHREAD_ONCE_INIT;

static void close_connection(void *value)
{
	close((int)(intptr_t)value - 1);
}

static void make_connection_key(void)
{
	if (pthread_key_create(&connection_key, close_connection))
		die("no thread key");
}

/* tell sends the listener one byte. One that is gone needs no telling. */
static void tell(char how)
{
	(void)!send(connection - 1, &how, 1, MSG_NOSIGNAL | MSG_DONTWAIT);
}

/*
 * hang_up ends the connection, after which a late answer reaches no later
 * request. At the limit the next request makes another; for any other error
 * the listener is gone, and this thread asks no more.
 */
static void hang_up(int error)
{
	int at_limit = error == EAGAIN || error == EWOULDBLOCK;
	if (at_limit)
		tell('l');
	fprintf(stderr, "rgwpause: %s: %s; the request goes on\n", socket_path,
	        at_limit ? "no answer within the limit" : error ? strerror(error) : "the listener hung up");
	close(connection - 1);
	pthread_setspecific(connection_key, NULL);
	connection = at_limit ? NONE : GONE;
}

static void dial(void)
{
	struct sockaddr_un address = {.sun_family = AF_UNIX};
	struct timeval timeout = {.tv_sec = limit};
	strcpy(address.sun_path, socket_path);
	pthread_once(&connection_once, make_connection_key);
	int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
	if (fd < 0)
		die("socket: %s", strerror(errno));
	connection = fd + 1;
	pthread_setspecific(connection_key, (void *)(intptr_t)connection);
	if (setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &timeout, sizeof timeout) ||
	    setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &timeout, sizeof timeout))
		die("setsockopt: %s", strerror(errno));
	while (connect(fd, (struct sockaddr *)&address, sizeof address)) {
		if (errno == EINTR)
			continue;
		hang_up(errno);
		return;
	}
}

/* How many of librados's functions this thread is in: what one of them sends
 * is the request already asked about. */
static __thread int depth;

/* ask describes a request and returns once it may be sent. */
static void ask(const char *form, word ioctx, word oid, const struct buffer *steps)
{
	static call get_pool, get_namespace;
	int saved = errno;
	if (!socket_path || depth)
		return;
	if (connection == NONE)
		dial();
	if (connection <= 0) {
		errno = saved;
		return;
	}
	char pool[1024] = "", namespace[1024] = "";
	/* An IoCtx is one pointer, which is C's rados_ioctx_t; none is open yet
	 * when it is NULL. */
	word impl = ioctx ? *(word *)ioctx : 0;
	if (impl) {
		if ((int)next(&get_pool, "rados_ioctx_get_pool_name")(impl, (word)pool, sizeof pool, 0, 0, 0, 0) < 0)
			die("a pool without a name, or one over %zu bytes", sizeof pool - 1);
		if ((int)next(&get_namespace, "rados_ioctx_get_namespace")(impl, (word)namespace, sizeof namespace, 0, 0, 0, 0) < 0)
			die("a namespace over %zu bytes", sizeof namespace - 1);
	}
	const struct string *object = (const struct string *)oid;
	struct buffer b = {0};
	append_field(&b, form, strlen(form));
	append_field(&b, pool, strlen(pool));
	append_field(&b, namespace, strlen(namespace));
	append_field(&b, object ? object->data : "", object ? object->len : 0);
	append_field(&b, steps ? steps->data : "", steps ? steps->len : 0);
	for (size_t sent = 0; sent < b.len;) {
		ssize_t n = send(connection - 1, b.data + sent, b.len - sent, MSG_NOSIGNAL);
		if (n >= 0) {
			sent += (size_t)n;
		} else if (errno != EINTR) {
			hang_up(errno);
			break;
		}
	}
	free(b.data);
	if (connection > 0) {
		char answer;
		ssize_t n;
		while ((n = recv(connection - 1, &answer, 1, 0)) < 0 && errno == EINTR)
			;
		if (n <= 0)
			hang_up(n ? errno : 0);
		else if (answer == 'r')
			tell('k');
	}
	errno = saved;
}

static void ask_named(const char *form, word ioctx, word oid, const char *s1, const char *s2)
{
	struct buffer steps = {0};
	if (!socket_path || depth)
		return;
	append_step(&steps, form, s1, s2);
	ask(form, ioctx, oid, &steps);
	free(steps.data);
}

static void ask_operation(const char *form, word ioctx, word oid, word operation)
{
	if (!socket_path || depth)
		return;
	struct operation *o = get(operation);
	ask(form, ioctx, oid, o ? &o->steps : NULL);
}

#define WRAP(symbol, before, after)                                        \
	word symbol(word a, word b, word c, word d, word e, word f, word g); \
	word symbol(word a, word b, word c, word d, word e, word f, word g)  \
	{                                                                    \
		static call real;                                            \
		before;                                                      \
		depth++;                                                     \
		word r = next(&real, #symbol)(a, b, c, d, e, f, g);          \
		depth--;                                                     \
		after;                                                       \
		return r;                                                    \
	}

/* An operation is made, moved and destroyed. */
WRAP(_ZN8librados7v14_2_015ObjectOperationC2Ev, forget(a), )
WRAP(_ZN8librados7v14_2_015ObjectOperationC2EOS1_, , moved(a, b))
WRAP(_ZN8librados7v14_2_015ObjectOperationaSEOS1_, , moved(a, b))
WRAP(_ZN8librados7v14_2_015ObjectOperationD2Ev, forget(a), )

/* A step is added to an operation: by its name alone, with the name of an
 * attribute, or with a class and its method. */
#define STEP(symbol, step) WRAP(symbol, add_step(a, step, NULL, NULL), )
#define STEP_NAMED(symbol, step) WRAP(symbol, add_step(a, step, (const char *)b, NULL), )
#define STEP_METHOD(symbol, step) WRAP(symbol, add_step(a, step, (const char *)b, (const char *)c), )

STEP(_ZN8librados7v14_2_015ObjectOperation13assert_existsEv, "assert_exists")
STEP_METHOD(_ZN8librados7v14_2_015ObjectOperation4execEPKcS3_RN4ceph6buffer7v15_2_04listE,
     "exec")
STEP_METHOD(_ZN8librados7v14_2_015ObjectOperation4execEPKcS3_RN4ceph6buffer7v15_2_04listEPNS0_25ObjectOperationCompletionE,
     "exec")
STEP_METHOD(_ZN8librados7v14_2_015ObjectOperation4execEPKcS3_RN4ceph6buffer7v15_2_04listEPS7_Pi,
     "exec")
STEP_NAMED(_ZN8librados7v14_2_015ObjectOperation8cmpxattrEPKchRKN4ceph6buffer7v15_2_04listE,
     "cmpxattr")
STEP_NAMED(_ZN8librados7v14_2_015ObjectOperation8cmpxattrEPKchm, "cmpxattr")
STEP(_ZN8librados7v14_2_019ObjectReadOperation14omap_get_keys2ERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEmPSt3setIS7_St4lessIS7_ESaIS7_EEPbPi,
     "omap_get_keys2")
STEP(_ZN8librados7v14_2_019ObjectReadOperation14omap_get_vals2ERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEmPSt3mapIS7_N4ceph6buffer7v15_2_04listESt4lessIS7_ESaISt4pairIS8_SE_EEEPbPi,
     "omap_get_vals2")
STEP(_ZN8librados7v14_2_019ObjectReadOperation15omap_get_headerEPN4ceph6buffer7v15_2_04listEPi,
     "omap_get_header")
STEP(_ZN8librados7v14_2_019ObjectReadOperation21omap_get_vals_by_keysERKSt3setINSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEESt4lessIS8_ESaIS8_EEPSt3mapIS8_N4ceph6buffer7v15_2_04listESA_SaISt4pairIKS8_SJ_EEEPi,
     "omap_get_vals_by_keys")
STEP(_ZN8librados7v14_2_019ObjectReadOperation4readEmmPN4ceph6buffer7v15_2_04listEPi,
     "read")
STEP(_ZN8librados7v14_2_019ObjectReadOperation5stat2EPmP8timespecPi,
     "stat2")
STEP_NAMED(_ZN8librados7v14_2_019ObjectReadOperation8getxattrEPKcPN4ceph6buffer7v15_2_04listEPi,
     "getxattr")
STEP(_ZN8librados7v14_2_019ObjectReadOperation9getxattrsEPSt3mapINSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEN4ceph6buffer7v15_2_04listESt4lessIS8_ESaISt4pairIKS8_SC_EEEPi,
     "getxattrs")
STEP(_ZN8librados7v14_2_020ObjectWriteOperation10omap_clearEv, "omap_clear")
STEP(_ZN8librados7v14_2_020ObjectWriteOperation10write_fullERKN4ceph6buffer7v15_2_04listE,
     "write_full")
STEP(_ZN8librados7v14_2_020ObjectWriteOperation12omap_rm_keysERKSt3setINSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEESt4lessIS8_ESaIS8_EE,
     "omap_rm_keys")
STEP(_ZN8librados7v14_2_020ObjectWriteOperation15omap_set_headerERKN4ceph6buffer7v15_2_04listE,
     "omap_set_header")
STEP(_ZN8librados7v14_2_020ObjectWriteOperation15set_alloc_hint2Emmj,
     "set_alloc_hint2")
STEP(_ZN8librados7v14_2_020ObjectWriteOperation5writeEmRKN4ceph6buffer7v15_2_04listE,
     "write")
STEP(_ZN8librados7v14_2_020ObjectWriteOperation6appendERKN4ceph6buffer7v15_2_04listE,
     "append")
STEP(_ZN8librados7v14_2_020ObjectWriteOperation6createEb, "create")
STEP(_ZN8librados7v14_2_020ObjectWriteOperation6mtime2EP8timespec, "mtime2")
STEP(_ZN8librados7v14_2_020ObjectWriteOperation6removeEv, "remove")
STEP_NAMED(_ZN8librados7v14_2_020ObjectWriteOperation7rmxattrEPKc, "rmxattr")
STEP(_ZN8librados7v14_2_020ObjectWriteOperation8omap_setERKSt3mapINSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEN4ceph6buffer7v15_2_04listESt4lessIS8_ESaISt4pairIKS8_SC_EEE,
     "omap_set")
STEP_NAMED(_ZN8librados7v14_2_020ObjectWriteOperation8setxattrEPKcOKN4ceph6buffer7v15_2_04listE,
     "setxattr")
STEP_NAMED(_ZN8librados7v14_2_020ObjectWriteOperation8setxattrEPKcRKN4ceph6buffer7v15_2_04listE,
     "setxattr")
STEP(_ZN8librados7v14_2_020ObjectWriteOperation8truncateEm, "truncate")

/* A request is sent: an operation, or a call that is one step itself. */
#define SEND(symbol, form) WRAP(symbol, ask_named(form, a, b, NULL, NULL), )
#define SEND_NAMED(symbol, form) WRAP(symbol, ask_named(form, a, b, (const char *)c, NULL), )
#define SEND_METHOD(symbol, form) WRAP(symbol, ask_named(form, a, b, (const char *)c, (const char *)d), )
#define SEND_OP(symbol, form, operation) WRAP(symbol, ask_operation(form, a, b, operation), )

SEND(_ZN8librados7v14_2_05IoCtx10aio_appendERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_13AioCompletionERKN4ceph6buffer7v15_2_04listEm,
     "aio_append")
SEND(_ZN8librados7v14_2_05IoCtx10aio_notifyERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_13AioCompletionERN4ceph6buffer7v15_2_04listEmPSF_,
     "aio_notify")
SEND(_ZN8librados7v14_2_05IoCtx10write_fullERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEERN4ceph6buffer7v15_2_04listE,
     "write_full")
SEND_OP(_ZN8librados7v14_2_05IoCtx11aio_operateERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_13AioCompletionEPNS0_19ObjectReadOperationEPN4ceph6buffer7v15_2_04listE,
        "aio_operate read", d)
SEND_OP(_ZN8librados7v14_2_05IoCtx11aio_operateERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_13AioCompletionEPNS0_19ObjectReadOperationEiPN4ceph6buffer7v15_2_04listE,
        "aio_operate read", d)
SEND_OP(_ZN8librados7v14_2_05IoCtx11aio_operateERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_13AioCompletionEPNS0_20ObjectWriteOperationE,
        "aio_operate write", d)
SEND_OP(_ZN8librados7v14_2_05IoCtx11aio_operateERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_13AioCompletionEPNS0_20ObjectWriteOperationEi,
        "aio_operate write", d)
SEND_OP(_ZN8librados7v14_2_05IoCtx11aio_operateERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_13AioCompletionEPNS0_20ObjectWriteOperationEiPKN13opentelemetry2v15trace11SpanContextE,
        "aio_operate write", d)
SEND(_ZN8librados7v14_2_05IoCtx12omap_rm_keysERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEERKSt3setIS7_St4lessIS7_ESaIS7_EE,
     "omap_rm_keys")
SEND(_ZN8librados7v14_2_05IoCtx21omap_get_vals_by_keysERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEERKSt3setIS7_St4lessIS7_ESaIS7_EEPSt3mapIS7_N4ceph6buffer7v15_2_04listESC_SaISt4pairIS8_SL_EEE,
     "omap_get_vals_by_keys")
SEND_METHOD(_ZN8librados7v14_2_05IoCtx4execERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPKcSB_RN4ceph6buffer7v15_2_04listESG_,
            "exec")
SEND(_ZN8librados7v14_2_05IoCtx4readERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEERN4ceph6buffer7v15_2_04listEmm,
     "read")
SEND(_ZN8librados7v14_2_05IoCtx4statERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPmPl,
     "stat")
SEND(_ZN8librados7v14_2_05IoCtx5stat2ERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPmP8timespec,
     "stat2")
SEND(_ZN8librados7v14_2_05IoCtx6createERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEb,
     "create")
SEND(_ZN8librados7v14_2_05IoCtx6removeERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEE,
     "remove")
SEND(_ZN8librados7v14_2_05IoCtx7notify2ERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEERN4ceph6buffer7v15_2_04listEmPSD_,
     "notify2")
SEND_OP(_ZN8librados7v14_2_05IoCtx7operateERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_19ObjectReadOperationEPN4ceph6buffer7v15_2_04listE,
        "operate read", c)
SEND_OP(_ZN8librados7v14_2_05IoCtx7operateERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_19ObjectReadOperationEPN4ceph6buffer7v15_2_04listEi,
        "operate read", c)
SEND_OP(_ZN8librados7v14_2_05IoCtx7operateERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_20ObjectWriteOperationE,
        "operate write", c)
SEND_OP(_ZN8librados7v14_2_05IoCtx7operateERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_20ObjectWriteOperationEi,
        "operate write", c)
SEND_OP(_ZN8librados7v14_2_05IoCtx7operateERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_20ObjectWriteOperationEiPKN13opentelemetry2v15trace11SpanContextE,
        "operate write", c)
SEND_NAMED(_ZN8librados7v14_2_05IoCtx8getxattrERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPKcRN4ceph6buffer7v15_2_04listE,
           "getxattr")
SEND_NAMED(_ZN8librados7v14_2_05IoCtx8setxattrERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPKcRN4ceph6buffer7v15_2_04listE,
           "setxattr")

#define SEND_AIO_METHOD(symbol, form) WRAP(symbol, ask_named(form, a, b, (const char *)d, (const char *)e), )
SEND_AIO_METHOD(_ZN8librados7v14_2_05IoCtx8aio_execERKNSt7__cxx1112basic_stringIcSt11char_traitsIcESaIcEEEPNS0_13AioCompletionEPKcSD_RN4ceph6buffer7v15_2_04listEPSH_,
                "aio_exec")

/* Tentacle's radosgw also sends through neorados, which it carries itself and
 * which calls the Objecter in libceph-common, as librados does there. Such a
 * request is asked about without its pool and its object. Squid's radosgw
 * carries the Objecter too, so its calls never come here; forms_test.go holds
 * the versions that make none. */
WRAP(_ZN8Objecter9op_submitEPNS_2OpEPmPi, ask("objecter", 0, 0, NULL), )
