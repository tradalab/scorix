package dev.scorix

import android.Manifest
import android.annotation.SuppressLint
import android.bluetooth.BluetoothDevice
import android.bluetooth.BluetoothGatt
import android.bluetooth.BluetoothGattCallback
import android.bluetooth.BluetoothGattCharacteristic
import android.bluetooth.BluetoothManager
import android.bluetooth.BluetoothProfile
import android.bluetooth.BluetoothStatusCodes
import android.bluetooth.le.ScanFilter
import android.bluetooth.le.ScanResult
import android.companion.AssociationInfo
import android.companion.AssociationRequest
import android.companion.BluetoothLeDeviceFilter
import android.companion.CompanionDeviceManager
import android.content.Context
import android.content.Intent
import android.content.IntentSender
import android.content.pm.PackageManager
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.ParcelUuid
import android.os.SystemClock
import java.util.UUID
import java.util.concurrent.TimeUnit
import java.util.concurrent.locks.ReentrantLock
import kotlin.concurrent.withLock

@SuppressLint("MissingPermission")
internal class BluetoothPlugin : BluetoothPluginBase() {
    private val main = Handler(Looper.getMainLooper())
    private val links = HashMap<String, Link>()
    private val sockets = HashMap<String, Classic>()
    private val opening = HashMap<String, android.bluetooth.BluetoothSocket>()
    private val connectLocks = java.util.concurrent.ConcurrentHashMap<String, Any>()
    private val io = java.util.concurrent.Executors.newCachedThreadPool()

    override fun connect(req: BtAddress, reply: Reply<Empty>) = needConnect(reply.call) { connect(req.address, reply.call) }

    override fun read(req: BtCharacteristic, reply: Reply<BtValue>) =
        needConnect(reply.call) { op(req.address, req.service, req.characteristic, reply.call) { g, c -> readOf(g, c) } }

    override fun write(req: BtWrite, reply: Reply<Empty>) =
        needConnect(reply.call) { op(req.address, req.service, req.characteristic, reply.call) { g, c -> writeOf(g, c, req.value) } }

    override fun bonded(req: Empty, reply: Reply<BtDevices>) = needConnect(reply.call) { bonded(reply) }

    override fun exchange(req: BtLine, reply: Reply<BtLine>) = needConnect(reply.call) { exchangeLine(req, reply) }

    override fun receive(req: BtReceive, reply: Reply<BtLines>) = needConnect(reply.call) { receiveLines(req, reply) }

    override fun hangup(req: BtAddress, reply: Reply<Empty>) {
        val (connecting, open) = synchronized(sockets) { opening.remove(req.address) to sockets.remove(req.address) }
        connecting?.runCatching { close() }
        open?.close()
        reply.resolve(Empty())
    }

    override fun disconnect(req: BtAddress, reply: Reply<Empty>) {
        links.remove(req.address)?.gatt?.close()
        reply.resolve(Empty())
    }

    override fun associate(req: BtService, reply: Reply<BtDevice>) {
        val call = reply.call
        val a = call.activity ?: return call.reject("no_activity", "pairing needs an Activity on screen")
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.O) {
            return call.reject("unavailable", "companion device pairing needs Android 8")
        }
        val filter = BluetoothLeDeviceFilter.Builder()
            .setScanFilter(ScanFilter.Builder().setServiceUuid(ParcelUuid.fromString(req.service)).build())
            .build()
        val request = AssociationRequest.Builder().addDeviceFilter(filter).setSingleDevice(false).build()
        val cdm = a.getSystemService(CompanionDeviceManager::class.java)
        val sent = { sender: IntentSender ->
            call.startSenderForResult(sender) { code, data ->
                if (code != android.app.Activity.RESULT_OK || data == null) {
                    call.reject("canceled", "no device was chosen")
                } else {
                    deviceOf(data)?.let {
                        reply.resolve(BtDevice(address = it.address, name = it.name ?: ""))
                    } ?: call.reject("failed", "the chooser returned no device")
                }
            }
        }
        val cb = object : CompanionDeviceManager.Callback() {
            @Deprecated("Below API 33 the only callback")
            override fun onDeviceFound(sender: IntentSender) = sent(sender)

            override fun onAssociationPending(sender: IntentSender) = sent(sender)

            override fun onFailure(error: CharSequence?) = call.reject("failed", error?.toString() ?: "pairing failed")
        }
        @Suppress("DEPRECATION")
        cdm.associate(request, cb, main)
    }

    override fun observe(req: BtObserve, reply: Reply<Empty>) {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.S) {
            return reply.reject("unavailable", "presence needs Android 12")
        }
        val c = ScorixHost.appContext ?: return reply.reject("unavailable", "no application context")
        val cdm = c.getSystemService(CompanionDeviceManager::class.java)
        try {
            @Suppress("DEPRECATION")
            if (req.on) cdm.startObservingDevicePresence(req.address) else cdm.stopObservingDevicePresence(req.address)
        } catch (e: Exception) {
            return reply.reject("failed", e.message ?: "presence refused")
        }
        reply.resolve(Empty())
    }

    private fun adapterOf(call: PluginCall): android.bluetooth.BluetoothAdapter? {
        val c = ScorixHost.appContext ?: return null.also { call.reject("unavailable", "no application context") }
        val a = c.getSystemService(BluetoothManager::class.java)?.adapter
            ?: return null.also { call.reject("unavailable", "this phone has no Bluetooth") }
        if (!a.isEnabled) return null.also { call.reject("off", "Bluetooth is off") }
        return a
    }

    private fun bonded(reply: Reply<BtDevices>) {
        val a = adapterOf(reply.call) ?: return
        reply.resolve(BtDevices(devices = a.bondedDevices.map { BtDevice(address = it.address, name = it.name ?: "") }))
    }

    private class Classic(val socket: android.bluetooth.BluetoothSocket) {
        val reader = socket.inputStream.bufferedReader()
        val writer = socket.outputStream
        @Volatile var stream: Stream? = null
        @Volatile var closed = false

        fun close() = try {
            closed = true
            socket.close()
        } catch (_: java.io.IOException) {
        }
    }

    private class Stream {
        val lock = ReentrantLock()
        val arrived = lock.newCondition()
        val lines = ArrayDeque<String>()
        var dropped = 0L
        var ended: String? = null
    }

    private class Received(val lines: List<String>, val dropped: Long, val ended: String?)

    private fun startReading(s: Classic): Stream {
        val st = Stream()
        s.stream = st
        io.execute {
            var why = "the device closed the connection"
            try {
                val line = StringBuilder()
                while (true) {
                    val ch = s.reader.read()
                    if (ch < 0) break
                    if (ch != '\n'.code && line.length < MAX_LINE) {
                        line.append(ch.toChar())
                        continue
                    }
                    if (ch != '\n'.code) line.append(ch.toChar())
                    val text = line.toString().trimEnd('\r')
                    line.setLength(0)
                    st.lock.withLock {
                        if (st.lines.size >= MAX_BUFFERED) {
                            st.lines.removeFirst()
                            st.dropped++
                        }
                        st.lines.addLast(text)
                        st.arrived.signalAll()
                    }
                }
            } catch (e: java.io.IOException) {
                why = e.message ?: "connection lost"
            }
            st.lock.withLock {
                st.ended = why
                st.arrived.signalAll()
            }
        }
        return st
    }

    private fun openClassic(a: android.bluetooth.BluetoothAdapter, address: String, uuid: UUID, call: PluginCall, cancelled: java.util.concurrent.atomic.AtomicBoolean): Pair<Classic, Boolean>? =
        synchronized(connectLocks.computeIfAbsent(address) { Any() }) { connectClassic(a, address, uuid, call, cancelled) }

    private fun connectClassic(a: android.bluetooth.BluetoothAdapter, address: String, uuid: UUID, call: PluginCall, cancelled: java.util.concurrent.atomic.AtomicBoolean): Pair<Classic, Boolean>? {
        if (cancelled.get()) return null
        synchronized(sockets) { sockets[address] }?.let { return it to true }
        var opened: android.bluetooth.BluetoothSocket? = null
        return try {
            val sock = a.getRemoteDevice(address).createRfcommSocketToServiceRecord(uuid).also { opened = it }
            synchronized(sockets) { opening[address] = sock }
            sock.connect()
            val s = Classic(sock)
            val wanted = synchronized(sockets) {
                (opening.remove(address, sock) && !cancelled.get()).also { if (it) sockets[address] = s }
            }
            if (!wanted) throw java.io.IOException("hung up while connecting")
            s to false
        } catch (e: java.io.IOException) {
            opened?.runCatching { close() }
            main.post { call.reject("failed", e.message ?: "could not connect") }
            null
        } catch (e: SecurityException) {
            opened?.runCatching { close() }
            main.post { call.reject("denied", e.message ?: "the user did not allow nearby devices") }
            null
        } catch (e: IllegalArgumentException) {
            main.post { call.reject("failed", e.message ?: "not a bluetooth address: $address") }
            null
        } finally {
            opened?.let { synchronized(sockets) { opening.remove(address, it) } }
        }
    }

    private fun receiveLines(req: BtReceive, reply: Reply<BtLines>) {
        val call = reply.call
        val a = adapterOf(call) ?: return
        val address = req.address
        val uuid = try {
            UUID.fromString(req.uuid)
        } catch (e: IllegalArgumentException) {
            return call.reject("invalid_request", "not a service uuid: ${req.uuid}")
        }
        val cancelled = java.util.concurrent.atomic.AtomicBoolean(false)
        call.onCancel { cancelled.set(true) }
        io.execute {
            for (attempt in 0..1) {
                if (cancelled.get()) return@execute
                val (s, kept) = openClassic(a, address, uuid, call, cancelled) ?: return@execute
                val st = synchronized(s) { s.stream ?: startReading(s) }
                val got = waitForLines(st, req.waitMs, cancelled) ?: return@execute
                if (got.ended == null) {
                    main.post { reply.resolve(BtLines(lines = got.lines, dropped = got.dropped)) }
                    return@execute
                }
                synchronized(sockets) { if (sockets[address] === s) sockets.remove(address) }
                val hungUp = s.closed
                s.close()
                if (got.lines.isNotEmpty() || hungUp) {
                    main.post { reply.resolve(BtLines(lines = got.lines, dropped = got.dropped)) }
                    return@execute
                }
                if (!kept || attempt == 1) {
                    main.post { call.reject("failed", got.ended) }
                    return@execute
                }
            }
        }
    }

    private fun waitForLines(st: Stream, waitMs: Long, cancelled: java.util.concurrent.atomic.AtomicBoolean): Received? = st.lock.withLock {
        val deadline = SystemClock.elapsedRealtime() + waitMs
        while (st.lines.isEmpty() && st.ended == null && !cancelled.get()) {
            val left = deadline - SystemClock.elapsedRealtime()
            if (left <= 0) break
            st.arrived.await(minOf(left, CANCEL_POLL_MS), TimeUnit.MILLISECONDS)
        }
        if (cancelled.get()) return@withLock null
        val out = Received(st.lines.toList(), st.dropped, st.ended)
        st.lines.clear()
        st.dropped = 0
        out
    }

    private fun exchangeLine(req: BtLine, reply: Reply<BtLine>) {
        val call = reply.call
        val a = adapterOf(call) ?: return
        val address = req.address
        val uuid = UUID.fromString(req.uuid)
        val line = req.line
        val cancelled = java.util.concurrent.atomic.AtomicBoolean(false)
        call.onCancel {
            cancelled.set(true)
            synchronized(sockets) { sockets.remove(address) }?.close()
        }
        io.execute {
            for (attempt in 0..1) {
                if (cancelled.get()) return@execute
                val (s, wasKept) = openClassic(a, address, uuid, call, cancelled) ?: return@execute
                val kept = if (wasKept) s else null
                try {
                    synchronized(s) {
                        if (s.stream != null) {
                            main.post { call.reject("busy", "$address is streaming to Receive; Hangup before Exchange") }
                            return@execute
                        }
                        s.writer.write(line)
                        s.writer.write('\n'.code)
                        s.writer.flush()
                        val answer = s.reader.readLine() ?: throw java.io.IOException("closed")
                        main.post { reply.resolve(BtLine(line = answer.toByteArray(Charsets.UTF_8))) }
                    }
                    return@execute
                } catch (e: java.io.IOException) {
                    synchronized(sockets) { if (sockets[address] === s) sockets.remove(address) }
                    s.close()
                    if (kept == null || attempt == 1) {
                        main.post { call.reject("failed", e.message ?: "connection lost") }
                        return@execute
                    }
                }
            }
        }
    }

    private companion object {
        const val MAX_LINE = 4096
        const val MAX_BUFFERED = 4096
        const val CANCEL_POLL_MS = 250L
    }

    private fun deviceOf(data: Intent): BluetoothDevice? {
        @Suppress("DEPRECATION")
        return when (val x = data.getParcelableExtra<android.os.Parcelable>(CompanionDeviceManager.EXTRA_DEVICE)) {
            is ScanResult -> x.device
            is BluetoothDevice -> x
            else -> if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
                data.getParcelableExtra(CompanionDeviceManager.EXTRA_ASSOCIATION, AssociationInfo::class.java)
                    ?.associatedDevice?.bleDevice?.device
            } else {
                null
            }
        }
    }

    private fun needConnect(call: PluginCall, then: () -> Unit) {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.S) return then()
        val c = ScorixHost.appContext ?: return call.reject("unavailable", "no application context")
        if (c.checkSelfPermission(Manifest.permission.BLUETOOTH_CONNECT) == PackageManager.PERMISSION_GRANTED) return then()
        call.requestPermissions(arrayOf(Manifest.permission.BLUETOOTH_CONNECT)) { ok ->
            if (ok) then() else call.reject("denied", "the user did not allow nearby devices")
        }
    }

    private inner class Link(val address: String) : BluetoothGattCallback() {
        var gatt: BluetoothGatt? = null
        var ready: PluginCall? = null
        var pending: PluginCall? = null

        override fun onConnectionStateChange(g: BluetoothGatt, status: Int, state: Int) {
            main.post {
                if (state == BluetoothProfile.STATE_CONNECTED && status == BluetoothGatt.GATT_SUCCESS) {
                    if (!g.requestMtu(517)) g.discoverServices()
                    return@post
                }
                links.remove(address)
                g.close()
                ready?.reject("failed", "connection lost (status $status)")
                pending?.reject("failed", "connection lost (status $status)")
                ready = null
                pending = null
            }
        }

        override fun onMtuChanged(g: BluetoothGatt, mtu: Int, status: Int) {
            main.post { g.discoverServices() }
        }

        override fun onServicesDiscovered(g: BluetoothGatt, status: Int) {
            main.post {
                if (status == BluetoothGatt.GATT_SUCCESS) ready?.resolve() else ready?.reject("failed", "service discovery failed ($status)")
                ready = null
            }
        }

        @Deprecated("Below API 33 the only read callback")
        override fun onCharacteristicRead(g: BluetoothGatt, c: BluetoothGattCharacteristic, status: Int) {
            @Suppress("DEPRECATION")
            done(status, c.value)
        }

        override fun onCharacteristicRead(g: BluetoothGatt, c: BluetoothGattCharacteristic, value: ByteArray, status: Int) = done(status, value)

        override fun onCharacteristicWrite(g: BluetoothGatt, c: BluetoothGattCharacteristic, status: Int) = done(status, null)

        private fun done(status: Int, value: ByteArray?) {
            main.post {
                val p = pending ?: return@post
                pending = null
                if (status != BluetoothGatt.GATT_SUCCESS) return@post p.reject("failed", "GATT status $status")
                p.resolve(BtValue(value = value ?: ByteArray(0)).toJson())
            }
        }
    }

    private fun connect(address: String, call: PluginCall) {
        val c = ScorixHost.appContext ?: return call.reject("unavailable", "no application context")
        val adapter = c.getSystemService(BluetoothManager::class.java)?.adapter
            ?: return call.reject("unavailable", "this phone has no Bluetooth")
        if (!adapter.isEnabled) return call.reject("off", "Bluetooth is off")
        links.remove(address)?.gatt?.close()
        val link = Link(address)
        link.ready = call
        links[address] = link
        link.gatt = adapter.getRemoteDevice(address).connectGatt(c, false, link, BluetoothDevice.TRANSPORT_LE)
        call.onCancel {
            links.remove(address)?.gatt?.close()
        }
    }

    private fun op(address: String, service: String, characteristic: String, call: PluginCall, run: (BluetoothGatt, BluetoothGattCharacteristic) -> Boolean) {
        val link = links[address] ?: return call.reject("not_connected", "connect first")
        val g = link.gatt ?: return call.reject("not_connected", "connect first")
        if (link.pending != null) return call.reject("busy", "another operation is in flight")
        val ch = g.getService(UUID.fromString(service))
            ?.getCharacteristic(UUID.fromString(characteristic))
            ?: return call.reject("not_found", "no such characteristic")
        link.pending = call
        if (!run(g, ch)) {
            link.pending = null
            call.reject("failed", "the operation could not start")
        }
    }

    private fun readOf(g: BluetoothGatt, c: BluetoothGattCharacteristic) = g.readCharacteristic(c)

    private fun writeOf(g: BluetoothGatt, c: BluetoothGattCharacteristic, value: ByteArray): Boolean =
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            g.writeCharacteristic(c, value, BluetoothGattCharacteristic.WRITE_TYPE_DEFAULT) == BluetoothStatusCodes.SUCCESS
        } else {
            @Suppress("DEPRECATION")
            c.writeType = BluetoothGattCharacteristic.WRITE_TYPE_DEFAULT
            @Suppress("DEPRECATION")
            c.value = value
            @Suppress("DEPRECATION")
            g.writeCharacteristic(c)
        }
}
