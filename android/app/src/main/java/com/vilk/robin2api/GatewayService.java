package com.vilk.robin2api;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.PendingIntent;
import android.app.Service;
import android.content.Context;
import android.content.Intent;
import android.content.SharedPreferences;
import android.content.pm.PackageInfo;
import android.content.pm.ServiceInfo;
import android.net.ConnectivityManager;
import android.net.LinkProperties;
import android.net.Network;
import android.os.Build;
import android.os.Handler;
import android.os.IBinder;
import android.os.Looper;
import android.util.Log;

import java.io.BufferedReader;
import java.io.File;
import java.io.FileInputStream;
import java.io.InputStreamReader;
import java.net.HttpURLConnection;
import java.net.InetAddress;
import java.net.InetSocketAddress;
import java.net.Socket;
import java.net.URL;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CopyOnWriteArraySet;
import java.util.concurrent.TimeUnit;

/**
 * 前台保活 Service：拉起并守护内嵌 Go 核心网关进程（librobin2api.so），
 * 挂起常驻通知防止切到其他 AI 客户端时被系统回收。
 */
public class GatewayService extends Service {
    private static final String TAG = "Robin2APIService";

    public static final String ACTION_START = "com.vilk.robin2api.ACTION_START";
    public static final String ACTION_STOP = "com.vilk.robin2api.ACTION_STOP";

    public static final String LISTEN_HOST = "127.0.0.1";
    public static final int LISTEN_PORT = 8787;
    public static final String BASE_URL = "http://" + LISTEN_HOST + ":" + LISTEN_PORT;
    public static final String API_V1_URL = BASE_URL + "/v1";

    public static final int STATE_STOPPED = 0;
    public static final int STATE_STARTING = 1;
    public static final int STATE_RUNNING = 2;
    public static final int STATE_ERROR = 3;

    private static final String CHANNEL_ID = "robin2api_gateway";
    private static final int NOTIFICATION_ID = 8787;
    private static final String PREFS_RUNTIME = "robin2api_runtime";
    private static final String KEY_SVC_VER_CODE = "svc_version_code";
    private static final String KEY_SVC_VER_NAME = "svc_version_name";
    private static final String KEY_LAST_PID = "gateway_pid";

    public interface StateListener {
        void onGatewayStateChanged(int state, String message);
    }

    private static final CopyOnWriteArraySet<StateListener> LISTENERS = new CopyOnWriteArraySet<>();
    private static final Handler MAIN_HANDLER = new Handler(Looper.getMainLooper());

    private static volatile int currentState = STATE_STOPPED;
    private static volatile String currentMessage = "网关未运行";

    private final Object procLock = new Object();
    private Process gatewayProcess;
    private volatile boolean stopping = false;

    public static int getState() {
        return currentState;
    }

    public static String getMessage() {
        return currentMessage;
    }

    public static void addListener(StateListener listener) {
        if (listener != null) {
            LISTENERS.add(listener);
        }
    }

    public static void removeListener(StateListener listener) {
        if (listener != null) {
            LISTENERS.remove(listener);
        }
    }

    public static void startGateway(Context context) {
        Intent intent = new Intent(context, GatewayService.class);
        intent.setAction(ACTION_START);
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            context.startForegroundService(intent);
        } else {
            context.startService(intent);
        }
    }

    public static void stopGateway(Context context) {
        Intent intent = new Intent(context, GatewayService.class);
        intent.setAction(ACTION_STOP);
        context.startService(intent);
    }

    @Override
    public void onCreate() {
        super.onCreate();
        ensureNotificationChannel();
    }

    @Override
    public int onStartCommand(Intent intent, int flags, int startId) {
        String action = intent != null ? intent.getAction() : ACTION_START;
        if (ACTION_STOP.equals(action)) {
            stopGatewayInternal();
            stopForegroundCompat();
            stopSelf();
            return START_NOT_STICKY;
        }

        stopping = false;
        promoteToForeground(buildNotification("Robin2API 启动中...", "正在拉起本地核心网关 " + LISTEN_HOST + ":" + LISTEN_PORT));
        startGatewayAsync();
        return START_STICKY;
    }

    @Override
    public void onDestroy() {
        stopGatewayInternal();
        super.onDestroy();
    }

    @Override
    public IBinder onBind(Intent intent) {
        return null;
    }

    private void startGatewayAsync() {
        final long curVerCode = getCurrentVersionCode();
        final String curVerName = getCurrentVersionName();
        final SharedPreferences prefs = getSharedPreferences(PREFS_RUNTIME, MODE_PRIVATE);
        final long prevVerCode = prefs.getLong(KEY_SVC_VER_CODE, -1L);
        final String prevVerName = prefs.getString(KEY_SVC_VER_NAME, "");
        final boolean upgraded = (prevVerCode != curVerCode) || !curVerName.equals(prevVerName);

        synchronized (procLock) {
            if (!upgraded && gatewayProcess != null && gatewayProcess.isAlive()) {
                if (currentState == STATE_RUNNING) {
                    updateNotification("Robin2API 运行中 · " + LISTEN_HOST + ":" + LISTEN_PORT,
                            "本地网关已就绪，可切至酒馆或 Cherry Studio 调用");
                }
                return;
            }
        }
        publishState(STATE_STARTING, upgraded ? "检测到版本升级，正在重启本地核心网关..." : "正在启动本地核心网关...");

        Thread worker = new Thread(() -> {
            try {
                // 覆盖安装或重启前彻底清理残留旧版 librobin2api.so 进程并等待 8787 端口释放
                terminateLingeringGatewayProcesses(prefs);

                File binFile = new File(getApplicationInfo().nativeLibraryDir, "librobin2api.so");
                if (!binFile.exists()) {
                    publishState(STATE_ERROR, "未找到核心二进制: " + binFile.getAbsolutePath());
                    stopForegroundCompat();
                    stopSelf();
                    return;
                }
                if (!binFile.canExecute()) {
                    // 部分系统 nativeLibraryDir 已带可执行位，这里仅做温和尝试
                    binFile.setExecutable(true, false);
                }

                // 严格保留 filesDir/data 下的用户账号凭据与配置，绝不清空
                File dataDir = new File(getFilesDir(), "data");
                if (!dataDir.exists() && !dataDir.mkdirs()) {
                    Log.w(TAG, "mkdirs failed for " + dataDir.getAbsolutePath());
                }
                boolean hasExistingState = new File(dataDir, "state.json").exists();

                List<String> cmd = new ArrayList<>();
                cmd.add(binFile.getAbsolutePath());
                cmd.add("serve");
                cmd.add("--host");
                cmd.add(LISTEN_HOST);
                cmd.add("--port");
                cmd.add(String.valueOf(LISTEN_PORT));
                cmd.add("--data-dir");
                cmd.add(dataDir.getAbsolutePath());

                ProcessBuilder pb = new ProcessBuilder(cmd);
                pb.directory(getFilesDir());
                pb.redirectErrorStream(true);

                Map<String, String> env = pb.environment();
                env.put("ROBIN_HOST", LISTEN_HOST);
                env.put("ROBIN_PORT", String.valueOf(LISTEN_PORT));
                env.put("ROBIN_DATA_DIR", dataDir.getAbsolutePath());
                env.put("HOME", getFilesDir().getAbsolutePath());
                env.put("TMPDIR", getCacheDir().getAbsolutePath());
                if (upgraded && (prevVerCode > 0L || hasExistingState)) {
                    // 覆盖升级场景通知后端在 /healthz 就绪后静默重新探活账号订阅、配额与模型资格
                    env.put("ROBIN_UPGRADE_REPROBE", "1");
                    if (!prevVerName.isEmpty()) {
                        env.put("ROBIN_PREV_VERSION", prevVerName);
                    }
                }

                String dnsServers = resolveActiveDnsServers();
                if (!dnsServers.isEmpty()) {
                    env.put("ROBIN_DNS_SERVERS", dnsServers);
                }

                Process proc;
                synchronized (procLock) {
                    if (stopping) {
                        return;
                    }
                    proc = pb.start();
                    gatewayProcess = proc;
                }
                int spawnedPid = extractProcessPid(proc);
                if (spawnedPid > 0) {
                    prefs.edit().putInt(KEY_LAST_PID, spawnedPid).apply();
                }

                final String[] lastLine = new String[]{""};
                Thread logDrainer = new Thread(() -> {
                    try (BufferedReader br = new BufferedReader(
                            new InputStreamReader(proc.getInputStream(), StandardCharsets.UTF_8))) {
                        String line;
                        while ((line = br.readLine()) != null) {
                            lastLine[0] = line;
                            Log.d(TAG, "[go] " + line);
                        }
                    } catch (Exception ignored) {
                    }
                }, "robin2api-log-drain");
                logDrainer.setDaemon(true);
                logDrainer.start();

                boolean ready = waitUntilHealthy(proc, 60, 150);
                if (stopping) {
                    return;
                }
                if (ready) {
                    prefs.edit()
                            .putLong(KEY_SVC_VER_CODE, curVerCode)
                            .putString(KEY_SVC_VER_NAME, curVerName)
                            .apply();
                    publishState(STATE_RUNNING, "运行中 · " + LISTEN_HOST + ":" + LISTEN_PORT);
                    updateNotification("Robin2API 运行中 · " + LISTEN_HOST + ":" + LISTEN_PORT,
                            "点击打开管理台 · API 地址 " + API_V1_URL);
                    watchProcessExit(proc, lastLine);
                } else {
                    String errDetail = lastLine[0] != null && !lastLine[0].isEmpty()
                            ? lastLine[0]
                            : "核心进程启动超时或异常退出";
                    publishState(STATE_ERROR, errDetail);
                    stopGatewayInternal();
                    stopForegroundCompat();
                    stopSelf();
                }
            } catch (Exception e) {
                Log.e(TAG, "failed to start gateway", e);
                publishState(STATE_ERROR, "启动失败: " + e.getMessage());
                stopForegroundCompat();
                stopSelf();
            }
        }, "robin2api-launcher");
        worker.setDaemon(true);
        worker.start();
    }

    private long getCurrentVersionCode() {
        try {
            PackageInfo pi = getPackageManager().getPackageInfo(getPackageName(), 0);
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
                return pi.getLongVersionCode();
            }
            return pi.versionCode;
        } catch (Exception e) {
            return 0L;
        }
    }

    private String getCurrentVersionName() {
        try {
            PackageInfo pi = getPackageManager().getPackageInfo(getPackageName(), 0);
            return pi.versionName != null ? pi.versionName : "";
        } catch (Exception e) {
            return "";
        }
    }

    private void terminateLingeringGatewayProcesses(SharedPreferences prefs) {
        Process oldProc;
        synchronized (procLock) {
            oldProc = gatewayProcess;
            gatewayProcess = null;
        }
        if (oldProc != null) {
            try {
                oldProc.destroy();
                if (!oldProc.waitFor(1500, TimeUnit.MILLISECONDS)) {
                    oldProc.destroyForcibly();
                }
            } catch (Exception ignored) {
                try {
                    oldProc.destroyForcibly();
                } catch (Exception ignored2) {
                }
            }
        }

        int myPid = android.os.Process.myPid();
        int lastPid = prefs.getInt(KEY_LAST_PID, -1);
        if (lastPid > 0 && lastPid != myPid) {
            killIfGatewayPid(lastPid);
            prefs.edit().remove(KEY_LAST_PID).apply();
        }

        // 额外扫描当前应用 UID 可读的 /proc/<pid>/cmdline，清理旧版未保存 PID 的残留 librobin2api.so 进程
        try {
            File procDir = new File("/proc");
            String[] entries = procDir.list();
            if (entries != null) {
                for (String name : entries) {
                    if (name == null || name.isEmpty() || !Character.isDigit(name.charAt(0))) {
                        continue;
                    }
                    try {
                        int pid = Integer.parseInt(name);
                        if (pid > 0 && pid != myPid && pid != lastPid) {
                            killIfGatewayPid(pid);
                        }
                    } catch (NumberFormatException ignored) {
                    }
                }
            }
        } catch (Exception ignored) {
        }

        // 等待 127.0.0.1:8787 端口彻底释放，避免新版启动时 bind: address already in use
        waitUntilPortReleased(2500);
    }

    private void killIfGatewayPid(int pid) {
        try {
            File cmdFile = new File("/proc/" + pid + "/cmdline");
            if (!cmdFile.exists() || !cmdFile.canRead()) {
                return;
            }
            byte[] buf = new byte[512];
            int n;
            try (FileInputStream fis = new FileInputStream(cmdFile)) {
                n = fis.read(buf);
            }
            if (n <= 0) {
                return;
            }
            String cmdline = new String(buf, 0, n, StandardCharsets.UTF_8);
            if (cmdline.contains("librobin2api.so")) {
                Log.i(TAG, "terminating lingering gateway process pid=" + pid);
                android.os.Process.killProcess(pid);
                try {
                    Thread.sleep(200);
                } catch (InterruptedException ignored) {
                }
            }
        } catch (Exception ignored) {
        }
    }

    private void waitUntilPortReleased(long maxWaitMs) {
        long deadline = System.currentTimeMillis() + maxWaitMs;
        while (System.currentTimeMillis() < deadline) {
            try (Socket s = new Socket()) {
                s.connect(new InetSocketAddress(LISTEN_HOST, LISTEN_PORT), 150);
                // 仍可连上说明旧进程尚未完全释放端口，稍等片刻
                try {
                    Thread.sleep(150);
                } catch (InterruptedException e) {
                    return;
                }
            } catch (Exception e) {
                // 连接失败表示端口已释放
                return;
            }
        }
    }

    private int extractProcessPid(Process proc) {
        if (proc == null) {
            return -1;
        }
        try {
            String s = proc.toString();
            int idx = s.indexOf("pid=");
            if (idx >= 0) {
                int start = idx + 4;
                int end = start;
                while (end < s.length() && Character.isDigit(s.charAt(end))) {
                    end++;
                }
                if (end > start) {
                    return Integer.parseInt(s.substring(start, end));
                }
            }
        } catch (Exception ignored) {
        }
        return -1;
    }

    private void watchProcessExit(Process proc, String[] lastLine) {
        try {
            int code = proc.waitFor();
            if (!stopping) {
                String msg = "网关进程意外退出 (code=" + code + ")";
                if (lastLine[0] != null && !lastLine[0].isEmpty()) {
                    msg = msg + ": " + lastLine[0];
                }
                publishState(STATE_ERROR, msg);
                stopForegroundCompat();
                stopSelf();
            }
        } catch (InterruptedException ignored) {
        }
    }

    private boolean waitUntilHealthy(Process proc, int attempts, long sleepMs) {
        for (int i = 0; i < attempts; i++) {
            if (stopping || !proc.isAlive()) {
                return false;
            }
            if (probeHealthz()) {
                return true;
            }
            try {
                Thread.sleep(sleepMs);
            } catch (InterruptedException e) {
                return false;
            }
        }
        return false;
    }

    private boolean probeHealthz() {
        HttpURLConnection conn = null;
        try {
            URL url = new URL(BASE_URL + "/healthz");
            conn = (HttpURLConnection) url.openConnection();
            conn.setConnectTimeout(600);
            conn.setReadTimeout(600);
            conn.setRequestMethod("GET");
            return conn.getResponseCode() == 200;
        } catch (Exception ignored) {
            return false;
        } finally {
            if (conn != null) {
                conn.disconnect();
            }
        }
    }

    private void stopGatewayInternal() {
        stopping = true;
        Process proc;
        synchronized (procLock) {
            proc = gatewayProcess;
            gatewayProcess = null;
        }
        if (proc != null) {
            try {
                proc.destroy();
                if (!proc.waitFor(1200, TimeUnit.MILLISECONDS)) {
                    proc.destroyForcibly();
                }
            } catch (Exception e) {
                try {
                    proc.destroyForcibly();
                } catch (Exception ignored) {
                }
            }
        }
        if (currentState != STATE_ERROR) {
            publishState(STATE_STOPPED, "网关已停止");
        }
    }

    private String resolveActiveDnsServers() {
        try {
            ConnectivityManager cm = (ConnectivityManager) getSystemService(Context.CONNECTIVITY_SERVICE);
            if (cm == null) {
                return "";
            }
            Network active = cm.getActiveNetwork();
            if (active == null) {
                return "";
            }
            LinkProperties lp = cm.getLinkProperties(active);
            if (lp == null || lp.getDnsServers() == null) {
                return "";
            }
            StringBuilder sb = new StringBuilder();
            for (InetAddress addr : lp.getDnsServers()) {
                String host = addr.getHostAddress();
                if (host != null && !host.isEmpty()) {
                    if (sb.length() > 0) {
                        sb.append(',');
                    }
                    sb.append(host);
                }
            }
            return sb.toString();
        } catch (Exception e) {
            Log.w(TAG, "resolveActiveDnsServers error", e);
            return "";
        }
    }

    private void ensureNotificationChannel() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            NotificationManager nm = (NotificationManager) getSystemService(Context.NOTIFICATION_SERVICE);
            if (nm != null) {
                NotificationChannel ch = new NotificationChannel(
                        CHANNEL_ID,
                        "Robin2API 本地网关保活",
                        NotificationManager.IMPORTANCE_LOW
                );
                ch.setDescription("保持 Robin2API 本地 AI 网关在后台持续运行");
                ch.setShowBadge(false);
                nm.createNotificationChannel(ch);
            }
        }
    }

    private Notification buildNotification(String title, String content) {
        Intent openIntent = new Intent(this, MainActivity.class);
        openIntent.setFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP | Intent.FLAG_ACTIVITY_CLEAR_TOP);
        int piFlags = PendingIntent.FLAG_UPDATE_CURRENT | PendingIntent.FLAG_IMMUTABLE;
        PendingIntent openPending = PendingIntent.getActivity(this, 1, openIntent, piFlags);

        Intent stopIntent = new Intent(this, GatewayService.class);
        stopIntent.setAction(ACTION_STOP);
        PendingIntent stopPending = PendingIntent.getService(this, 2, stopIntent, piFlags);

        Notification.Builder builder;
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            builder = new Notification.Builder(this, CHANNEL_ID);
        } else {
            builder = new Notification.Builder(this);
        }
        builder.setSmallIcon(R.drawable.ic_stat_robin)
                .setContentTitle(title)
                .setContentText(content)
                .setOngoing(true)
                .setOnlyAlertOnce(true)
                .setContentIntent(openPending)
                .addAction(new Notification.Action.Builder(null, "停止服务", stopPending).build());

        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            builder.setForegroundServiceBehavior(Notification.FOREGROUND_SERVICE_IMMEDIATE);
        }
        return builder.build();
    }

    private void promoteToForeground(Notification notif) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            startForeground(NOTIFICATION_ID, notif, ServiceInfo.FOREGROUND_SERVICE_TYPE_DATA_SYNC);
        } else {
            startForeground(NOTIFICATION_ID, notif);
        }
    }

    private void updateNotification(String title, String content) {
        NotificationManager nm = (NotificationManager) getSystemService(Context.NOTIFICATION_SERVICE);
        if (nm != null) {
            nm.notify(NOTIFICATION_ID, buildNotification(title, content));
        }
    }

    private void stopForegroundCompat() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
            stopForeground(STOP_FOREGROUND_REMOVE);
        } else {
            stopForeground(true);
        }
    }

    private static void publishState(int state, String msg) {
        currentState = state;
        currentMessage = msg != null ? msg : "";
        MAIN_HANDLER.post(() -> {
            for (StateListener l : LISTENERS) {
                l.onGatewayStateChanged(currentState, currentMessage);
            }
        });
    }
}
