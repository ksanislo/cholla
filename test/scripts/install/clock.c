// Shifts the wall clock of a program by the seconds in /var/tmp/clock, for test-install.sh.
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <sys/time.h>
#include <time.h>

static long shift(void) {
	long by = 0;
	FILE *f = fopen("/var/tmp/clock", "r");
	if (f) {
		if (fscanf(f, "%ld", &by) != 1) by = 0;
		fclose(f);
	}
	return by;
}

time_t time(time_t *t) {
	struct timespec now;
	clock_gettime(CLOCK_REALTIME, &now);
	if (t) *t = now.tv_sec;
	return now.tv_sec;
}

int clock_gettime(clockid_t id, struct timespec *ts) {
	static int (*real)(clockid_t, struct timespec *);
	if (!real) real = (int (*)(clockid_t, struct timespec *))dlsym(RTLD_NEXT, "clock_gettime");
	int result = real(id, ts);
	if (result == 0 && id == CLOCK_REALTIME) ts->tv_sec += shift();
	return result;
}

int gettimeofday(struct timeval *tv, void *zone) {
	struct timespec now;
	(void)zone;
	clock_gettime(CLOCK_REALTIME, &now);
	tv->tv_sec = now.tv_sec;
	tv->tv_usec = now.tv_nsec / 1000;
	return 0;
}
