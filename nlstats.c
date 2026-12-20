/* A trimmed-down version of getdelays.c
 * (original in /usr/share/doc/linux-doc/accounting/getdelays.c.gz)
 * The idea is to use netlink to access task stats in two ways:
 * - register for all exit events, thus getting stats about all processes at death time (even the very short lived ones)
 * - ask for a given process current stats. Thus we can sample long lived processes.
 *
 * All the API is described in:
 * https://www.kernel.org/doc/Documentation/accounting/taskstats.txt
 * https://www.kernel.org/doc/Documentation/accounting/taskstats-struct.txt
 * https://www.kernel.org/doc/Documentation/accounting/cgroupstats.txt
 */

#include <stdio.h>
#include <stdlib.h>
#include <stdarg.h>
#include <stddef.h>
#include <stdint.h>
#include <errno.h>
#include <unistd.h>
#include <poll.h>
#include <string.h>
#include <fcntl.h>
#include <pthread.h>
#include <sys/types.h>
#include <sys/stat.h>
#include <sys/socket.h>
#include <sys/wait.h>
#include <signal.h>

#include <linux/netlink.h>
#include <linux/genetlink.h>
#include <linux/taskstats.h>
//#include <linux/cgroupstats.h>

#ifndef NO_GO
#include "_cgo_export.h"
#endif

/*
 * Generic macros for dealing with netlink sockets. Might be duplicated
 * elsewhere. It is recommended that commercial grade applications use
 * libnl or libnetlink and use the interfaces provided by the library
 */
#define GENLMSG_DATA(glh)	((void *)(NLMSG_DATA(glh) + GENL_HDRLEN))
#define GENLMSG_PAYLOAD(glh)	(NLMSG_PAYLOAD(glh, 0) - GENL_HDRLEN)
#define NLA_DATA(na)		((void *)((char *)(na) + NLA_HDRLEN))
#define NLA_PAYLOAD(len)	((int)(len) - NLA_HDRLEN)

static int dbg = 0;		// 1 for debug mode.
static int nl_exit_sd = -1;	// socket receiving exit stats
static int nl_query_sd = -1;	// socket to request/get tgid stats
static __u16 id;
static __u32 mypid;

#define ERR_MSG_SIZE 2048
#define MAX_MSG_SIZE 16384
#define DEFAULT_RCVBUF (4 * 1024 * 1024)

static char error_msg_buf[ERR_MSG_SIZE];
static pthread_mutex_t error_mutex = PTHREAD_MUTEX_INITIALIZER;

/* Store the last error message. Thread-safe. */
static void
set_error (const char *fmt, ...)
{
  va_list ap;
  pthread_mutex_lock (&error_mutex);
  va_start (ap, fmt);
  vsnprintf (error_msg_buf, sizeof (error_msg_buf), fmt, ap);
  va_end (ap);
  pthread_mutex_unlock (&error_mutex);
  if (dbg)
    fprintf (stderr, "CError: %s\n", error_msg_buf);
}

/* Copy the last error message to buf. Called from Go. */
void
get_error_msg (char *buf, size_t len)
{
  if (!buf || len == 0)
    return;
  pthread_mutex_lock (&error_mutex);
  snprintf (buf, len, "%s", error_msg_buf);
  pthread_mutex_unlock (&error_mutex);
}

#define err(fmt, arg...) set_error (fmt, ##arg)
#define PRINTF(fmt, arg...) do { if (dbg) fprintf (stderr, fmt, ##arg); } while (0)

struct msgtemplate
{
  struct nlmsghdr n;
  struct genlmsghdr g;
  char buf[MAX_MSG_SIZE];
};

static int get_family_id (int sd);

/*
 * Create a raw netlink socket and bind
 */
static int
create_nl_socket (int protocol)
{
  int fd;
  struct sockaddr_nl local;
  int rcvbufsz = DEFAULT_RCVBUF;

  fd = socket (AF_NETLINK, SOCK_RAW | SOCK_CLOEXEC, protocol);
  if (fd < 0)
    {
      err ("socket: %s", strerror (errno));
      return -1;
    }

  if (setsockopt (fd, SOL_SOCKET, SO_RCVBUFFORCE,
		  &rcvbufsz, sizeof (rcvbufsz)) < 0)
    {
      if (setsockopt (fd, SOL_SOCKET, SO_RCVBUF,
		      &rcvbufsz, sizeof (rcvbufsz)) < 0)
	{
	  err ("Unable to set socket rcv buf size to %d: %s",
	       rcvbufsz, strerror (errno));
	  close (fd);
	  return -1;
	}
    }

  memset (&local, 0, sizeof (local));
  local.nl_family = AF_NETLINK;

  if (bind (fd, (struct sockaddr *) &local, sizeof (local)) < 0)
    {
      err ("bind: %s", strerror (errno));
      close (fd);
      return -1;
    }

  {
    int fid = get_family_id (fd);
    if (!fid)
      {
	err ("Error getting family id, errno %d", errno);
	close (fd);
	return -1;
      }
    id = (__u16) fid;
  }
  PRINTF ("family id %d\n", id);

  return fd;
}

static int
send_cmd (int sd, __u16 nlmsg_type, __u32 nlmsg_pid,
	  __u8 genl_cmd, __u16 nla_type, void *nla_data, int nla_len)
{
  struct nlattr *na;
  struct sockaddr_nl nladdr;
  ssize_t r;
  struct msgtemplate msg;

  if (nla_len < 0 ||
      (size_t) nla_len >
      (size_t) MAX_MSG_SIZE - NLA_HDRLEN)
    {
      err ("invalid netlink payload length %d", nla_len);
      return -1;
    }

  memset (&msg, 0, sizeof (msg));
  msg.n.nlmsg_len = NLMSG_LENGTH (GENL_HDRLEN);
  msg.n.nlmsg_type = nlmsg_type;
  msg.n.nlmsg_flags = NLM_F_REQUEST;
  msg.n.nlmsg_seq = 0;
  msg.n.nlmsg_pid = nlmsg_pid;
  msg.g.cmd = genl_cmd;
  msg.g.version = 0x1;

  na = (struct nlattr *) GENLMSG_DATA (&msg);
  na->nla_type = nla_type;
  na->nla_len = (__u16) (NLA_HDRLEN + nla_len);
  if (nla_len > 0 && nla_data)
    memcpy (NLA_DATA (na), nla_data, (size_t) nla_len);
  msg.n.nlmsg_len += NLMSG_ALIGN (na->nla_len);
  if (msg.n.nlmsg_len > (unsigned int) (NLMSG_HDRLEN + GENL_HDRLEN + MAX_MSG_SIZE))
    {
      err ("netlink message too large (%u bytes)", msg.n.nlmsg_len);
      return -1;
    }

  memset (&nladdr, 0, sizeof (nladdr));
  nladdr.nl_family = AF_NETLINK;

  do
    {
      r = sendto (sd, &msg, msg.n.nlmsg_len, 0,
		  (struct sockaddr *) &nladdr, sizeof (nladdr));
    }
  while (r < 0 && errno == EINTR);

  if (r < 0)
    {
      err ("sendto: %s", strerror (errno));
      return -1;
    }
  if ((size_t) r != msg.n.nlmsg_len)
    {
      err ("sendto: short write (%zd of %u bytes)", r, msg.n.nlmsg_len);
      return -1;
    }
  return 0;
}

/*
 * Probe the controller in genetlink to find the family id
 * for the TASKSTATS family
 */
static int
get_family_id (int sd)
{
  struct
  {
    struct nlmsghdr n;
    struct genlmsghdr g;
    char buf[1024];
  } ans;
  char famname[] = TASKSTATS_GENL_NAME;
  int id = 0, rep_len, rc;
  int payload, off;

  memset (&ans, 0, sizeof (ans));
  rc = send_cmd (sd, GENL_ID_CTRL, (__u32) getpid (), CTRL_CMD_GETFAMILY,
		 CTRL_ATTR_FAMILY_NAME, (void *) famname,
		 (int) sizeof (famname));
  if (rc < 0)
    return 0;

  do
    {
      rep_len = (int) recv (sd, &ans, sizeof (ans), 0);
    }
  while (rep_len < 0 && errno == EINTR);

  if (rep_len < (int) sizeof (struct nlmsghdr))
    {
      if (rep_len >= 0)
	err ("short family reply (%d bytes)", rep_len);
      else
	err ("recv family id: %s", strerror (errno));
      return 0;
    }
  if (!NLMSG_OK ((&ans.n), rep_len) ||
      ans.n.nlmsg_len > (unsigned int) rep_len)
    {
      err ("malformed family reply");
      return 0;
    }
  if (ans.n.nlmsg_type == NLMSG_ERROR)
    {
      if (rep_len >= (int) NLMSG_LENGTH (sizeof (struct nlmsgerr)))
	{
	  struct nlmsgerr *e = (struct nlmsgerr *) NLMSG_DATA (&ans);
	  if (e->error != 0)
	    err ("family id error %d: %s", e->error, strerror (-e->error));
	}
      return 0;
    }

  payload = (int) ans.n.nlmsg_len - NLMSG_HDRLEN - GENL_HDRLEN;
  if (payload < 0)
    return 0;

  {
    char *base = (char *) GENLMSG_DATA (&ans.n);
    off = 0;
    while (off + (int) sizeof (struct nlattr) <= payload)
      {
	struct nlattr *na = (struct nlattr *) (base + off);
	int alen;

	if (na->nla_len < NLA_HDRLEN)
	  break;
	alen = (int) NLA_ALIGN (na->nla_len);
	if (alen > payload - off)
	  break;
	if ((na->nla_type & NLA_TYPE_MASK) == CTRL_ATTR_FAMILY_ID &&
	    NLA_PAYLOAD (na->nla_len) >= (int) sizeof (__u16))
	  {
	    __u16 family_id;
	    memcpy (&family_id, NLA_DATA (na), sizeof (family_id));
	    id = (int) family_id;
	    break;
	  }
	off += alen;
      }
  }
  return id;
}

/*
 * Copy/validate a TASKSTATS_TYPE_STATS attribute and call the Go callback.
 * The attribute payload may be unaligned, so copy it into an aligned struct.
 */
static void
parse_stats_attr (const struct nlattr *na, int is_exit)
{
  struct taskstats st;
  char comm[TS_COMM_LEN + 1];
  int payload = NLA_PAYLOAD ((int) na->nla_len);
  size_t need = offsetof (struct taskstats, ac_stime) + sizeof (st.ac_stime);
  size_t n;
  unsigned long long cpu;
  int pid, ppid;
#ifndef NO_GO
  int cec = 1;
#endif

  if (payload < (int) need)
    {
      PRINTF ("short taskstats payload: %d < %zu\n", payload, need);
      return;
    }

  memset (&st, 0, sizeof (st));
  n = (size_t) payload;
  if (n > sizeof (st))
    n = sizeof (st);
  memcpy (&st, NLA_DATA (na), n);

  memcpy (comm, st.ac_comm, TS_COMM_LEN);
  comm[TS_COMM_LEN] = '\0';
  cpu = (unsigned long long) st.ac_utime + (unsigned long long) st.ac_stime;
  pid = (int) st.ac_pid;
  ppid = (int) st.ac_ppid;

#ifndef NO_GO
  if (payload >= (int) (offsetof (struct taskstats, ac_tgid) +
			sizeof (st.ac_tgid)) && st.ac_tgid != 0)
    cec = (st.ac_tgid == st.ac_pid) ? 1 : 0;

  if (is_exit)
    goExitStats (pid, ppid, cpu, comm, cec);
  else
    goUpdateStats (pid, ppid, cpu, comm);
#else
  (void) is_exit;
  PRINTF ("   pid:%d ppid:%d cpu:%llu cmd:%s\n",
	  pid, ppid, cpu, comm);
#endif
}

/*
 * Parse a nested TASKSTATS_TYPE_AGGR_{PID,TGID} attribute.
 */
static void
parse_aggr_attr (const struct nlattr *aggr, int is_exit)
{
  char *base = (char *) NLA_DATA (aggr);
  int len = NLA_PAYLOAD ((int) aggr->nla_len);
  int off = 0;

  while (off + (int) sizeof (struct nlattr) <= len)
    {
      struct nlattr *na = (struct nlattr *) (base + off);
      int alen;

      if (na->nla_len < NLA_HDRLEN)
	break;
      alen = (int) NLA_ALIGN (na->nla_len);
      if (alen > len - off)
	break;

      switch (na->nla_type & NLA_TYPE_MASK)
	{
	case TASKSTATS_TYPE_STATS:
	  parse_stats_attr (na, is_exit);
	  break;
	case TASKSTATS_TYPE_PID:
	case TASKSTATS_TYPE_TGID:
	case TASKSTATS_TYPE_NULL:
	default:
	  break;
	}
      off += alen;
    }
}

/*
 * Parse a TASKSTATS_CMD_NEW reply/event. Only AGGR_PID records are used;
 * AGGR_TGID is the kernel's duplicate thread-group aggregate and must not
 * be counted as another process exit.
 */
static void
parse_taskstats_message (const struct msgtemplate *msg, int is_exit)
{
  char *base;
  int len, off = 0;

  if (msg->n.nlmsg_len < NLMSG_LENGTH (GENL_HDRLEN))
    return;
  len = (int) msg->n.nlmsg_len - NLMSG_HDRLEN - GENL_HDRLEN;
  if (len < 0)
    return;
  base = (char *) GENLMSG_DATA (&msg->n);

  while (off + (int) sizeof (struct nlattr) <= len)
    {
      struct nlattr *na = (struct nlattr *) (base + off);
      int alen;

      if (na->nla_len < NLA_HDRLEN)
	break;
      alen = (int) NLA_ALIGN (na->nla_len);
      if (alen > len - off)
	break;

      switch (na->nla_type & NLA_TYPE_MASK)
	{
	case TASKSTATS_TYPE_AGGR_PID:
	  parse_aggr_attr (na, is_exit);
	  break;
	case TASKSTATS_TYPE_AGGR_TGID:
	  /* Duplicate group aggregate sent with the last thread exit. */
	  break;
	default:
	  break;
	}
      off += alen;
    }
}

/*
 * Init the nlstat C module.
 */
int
init_nlstats (void)
{
  mypid = (__u32) getpid ();
  return 0;
}

/*
 * Init the tgid netlink socket.
 */
int
init_tgid_stats (void)
{
  if ((nl_query_sd = create_nl_socket (NETLINK_GENERIC)) < 0)
    {
      /* create_nl_socket already set a detailed error. */
      return -1;
    }
  return 0;
}

void
cleanup_nlstats (void)
{
  if (nl_query_sd >= 0)
    {
      close (nl_query_sd);
      nl_query_sd = -1;
    }
  if (nl_exit_sd >= 0)
    {
      close (nl_exit_sd);
      nl_exit_sd = -1;
    }
}

/*
 * Read the pid netlink socket to get stats we previously asked for.
 */
static int
get_pid_stats (void)
{
  struct msgtemplate msg;

  while (1)
    {
      int rep_len;

      do
	{
	  rep_len = (int) recv (nl_query_sd, &msg, sizeof (msg), 0);
	}
      while (rep_len < 0 && errno == EINTR);

      if (rep_len < 0)
	{
	  err ("recv pid stats: %s", strerror (errno));
	  return -1;
	}
      if (rep_len < (int) sizeof (struct nlmsghdr))
	{
	  err ("short netlink reply (%d bytes)", rep_len);
	  return -1;
	}
      if (!NLMSG_OK ((&msg.n), rep_len) ||
	  msg.n.nlmsg_len > (unsigned int) rep_len)
	{
	  err ("truncated or malformed netlink reply");
	  return -1;
	}

      if (msg.n.nlmsg_type == NLMSG_ERROR)
	{
	  struct nlmsgerr *nl_err;
	  if (rep_len < (int) NLMSG_LENGTH (sizeof (struct nlmsgerr)))
	    {
	      err ("short netlink error reply");
	      return -1;
	    }
	  nl_err = (struct nlmsgerr *) NLMSG_DATA (&msg);
	  if (nl_err->error == 0)
	    continue;		/* ACK; wait for the actual reply. */
	  if (nl_err->error == -ESRCH)
	    return 0;		/* Process vanished while scanning /proc. */
	  err ("pid stats error %d: %s", nl_err->error,
	       strerror (-nl_err->error));
	  return -1;
	}

      if (msg.n.nlmsg_type != id || msg.g.cmd != TASKSTATS_CMD_NEW)
	continue;

      parse_taskstats_message (&msg, 0);
      return 0;
    }
}

/*
 * Request stats regarding a given pid.
 * Send a request using netlink.
 */
int
request_pid_stats (unsigned int pid)
{
  __u32 upid = (__u32) pid;
  int rc;

  rc = send_cmd (nl_query_sd, id, mypid, TASKSTATS_CMD_GET,
		 TASKSTATS_CMD_ATTR_PID, &upid, sizeof (upid));
  if (rc < 0)
    {
      err ("error sending pid cmd for %u", pid);
      return -1;
    }
  return get_pid_stats ();
}

/* Build a cpulist covering all possible CPUs. */
static void
build_cpumask (char *buf, size_t len)
{
  FILE *f = fopen ("/sys/devices/system/cpu/possible", "r");
  if (f)
    {
      if (fgets (buf, (int) len, f))
	{
	  size_t l = strlen (buf);
	  while (l > 0 && (buf[l - 1] == '\n' || buf[l - 1] == '\r' ||
			   buf[l - 1] == ' ' || buf[l - 1] == '\t'))
	    buf[--l] = '\0';
	}
      fclose (f);
    }
  if (buf[0] == '\0')
    {
      long n = sysconf (_SC_NPROCESSORS_CONF);
      if (n > 1)
	snprintf (buf, len, "0-%ld", n - 1);
      else
	snprintf (buf, len, "0");
    }
}

/*
 * Use netlink to receive all task exit stats.
 * This function will not return unless a fatal error occurs.
 */
int
get_exit_stats (void)
{
  struct msgtemplate msg;
  char cpumask[512];
  int registered = 0;

  if ((nl_exit_sd = create_nl_socket (NETLINK_GENERIC)) < 0)
    return -1;

  cpumask[0] = '\0';
  build_cpumask (cpumask, sizeof (cpumask));
  PRINTF ("cpumask %s\n", cpumask);

  mypid = (__u32) getpid ();
  if (send_cmd (nl_exit_sd, id, mypid, TASKSTATS_CMD_GET,
		TASKSTATS_CMD_ATTR_REGISTER_CPUMASK,
		cpumask, (int) strlen (cpumask) + 1) < 0)
    goto err;
  registered = 1;

  while (1)
    {
      int rep_len;

      do
	{
	  rep_len = (int) recv (nl_exit_sd, &msg, sizeof (msg), 0);
	}
      while (rep_len < 0 && errno == EINTR);

      if (rep_len < 0)
	{
	  if (errno == ENOBUFS)
	    continue;		/* Some exit events were dropped by the kernel. */
	  err ("recv exit stats: %s", strerror (errno));
	  goto done;
	}
      if (rep_len < (int) sizeof (struct nlmsghdr))
	continue;
      if (!NLMSG_OK ((&msg.n), rep_len) ||
	  msg.n.nlmsg_len > (unsigned int) rep_len)
	continue;		/* Truncated/malformed: drop this event. */

      if (msg.n.nlmsg_type == NLMSG_ERROR)
	{
	  struct nlmsgerr *nl_err;
	  if (rep_len < (int) NLMSG_LENGTH (sizeof (struct nlmsgerr)))
	    continue;
	  nl_err = (struct nlmsgerr *) NLMSG_DATA (&msg);
	  if (nl_err->error == 0)
	    continue;
	  err ("exit stats error %d: %s", nl_err->error,
	       strerror (-nl_err->error));
	  goto done;
	}

      if (msg.n.nlmsg_type != id || msg.g.cmd != TASKSTATS_CMD_NEW)
	continue;
      parse_taskstats_message (&msg, 1);
    }

done:
  if (registered)
    {
      if (send_cmd (nl_exit_sd, id, mypid, TASKSTATS_CMD_GET,
		    TASKSTATS_CMD_ATTR_DEREGISTER_CPUMASK,
		    cpumask, (int) strlen (cpumask) + 1) < 0)
	PRINTF ("deregister cpumask failed\n");
    }
err:
  if (nl_exit_sd >= 0)
    {
      close (nl_exit_sd);
      nl_exit_sd = -1;
    }
  return -1;
}

#ifdef NO_GO
int
main (int argc, char *argv[])
{
  unsigned int pid = 1;
  int rc;
  char msg[ERR_MSG_SIZE];

  if (argc > 1)
    pid = (unsigned int) strtoul (argv[1], NULL, 10);
  if (init_nlstats () < 0)
    return 1;
  if (init_tgid_stats () < 0)
    {
      get_error_msg (msg, sizeof (msg));
      fprintf (stderr, "%s\n", msg);
      return 1;
    }
  rc = request_pid_stats (pid);
  if (rc < 0)
    {
      get_error_msg (msg, sizeof (msg));
      fprintf (stderr, "request_pid_stats(%u): %s\n", pid, msg);
    }
  cleanup_nlstats ();
  return rc < 0 ? 1 : 0;
}
#endif
