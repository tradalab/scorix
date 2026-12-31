package dev.scorix

import android.os.CancellationSignal
import android.os.Handler
import android.os.Looper
import androidx.credentials.ClearCredentialStateRequest
import androidx.credentials.CredentialManager
import androidx.credentials.CredentialManagerCallback
import androidx.credentials.CustomCredential
import androidx.credentials.GetCredentialRequest
import androidx.credentials.GetCredentialResponse
import androidx.credentials.exceptions.ClearCredentialException
import androidx.credentials.exceptions.GetCredentialCancellationException
import androidx.credentials.exceptions.GetCredentialException
import androidx.credentials.exceptions.GetCredentialProviderConfigurationException
import androidx.credentials.exceptions.GetCredentialUnsupportedException
import androidx.credentials.exceptions.NoCredentialException
import com.google.android.libraries.identity.googleid.GetGoogleIdOption
import com.google.android.libraries.identity.googleid.GetSignInWithGoogleOption
import com.google.android.libraries.identity.googleid.GoogleIdTokenCredential
import com.google.android.libraries.identity.googleid.GoogleIdTokenParsingException
import java.util.concurrent.Executor

internal class GoogleSignInPlugin : GoogleSignInPluginBase() {
    private val main = Handler(Looper.getMainLooper())
    private val onMain = Executor { main.post(it) }

    override fun signIn(req: GoogleSignInRequest, reply: Reply<GoogleCredential>) {
        val a = reply.call.activity ?: return reply.reject("no_activity", "Google sign-in needs an Activity on screen")
        if (req.serverClientId.isEmpty() || req.nonce.isEmpty()) {
            return reply.reject("invalid", "a Google sign-in needs the server client id and a nonce")
        }
        val option = if (req.auto) {
            GetGoogleIdOption.Builder()
                .setServerClientId(req.serverClientId)
                .setFilterByAuthorizedAccounts(true)
                .setAutoSelectEnabled(true)
                .setNonce(req.nonce)
                .build()
        } else {
            GetSignInWithGoogleOption.Builder(req.serverClientId).setNonce(req.nonce).build()
        }
        val request = GetCredentialRequest.Builder().addCredentialOption(option).build()
        val cancel = CancellationSignal()
        reply.call.onCancel { cancel.cancel() }
        reply.call.coverScreen()
        CredentialManager.create(a).getCredentialAsync(a, request, cancel, onMain,
            object : CredentialManagerCallback<GetCredentialResponse, GetCredentialException> {
                override fun onResult(result: GetCredentialResponse) {
                    val c = result.credential
                    if (c !is CustomCredential || c.type != GoogleIdTokenCredential.TYPE_GOOGLE_ID_TOKEN_CREDENTIAL) {
                        return reply.reject("failed", "the credential returned is not a Google ID token")
                    }
                    try {
                        val g = GoogleIdTokenCredential.createFrom(c.data)
                        reply.resolve(GoogleCredential(idToken = g.idToken, email = g.id, displayName = g.displayName ?: ""))
                    } catch (e: GoogleIdTokenParsingException) {
                        reply.reject("failed", e.message ?: "the Google ID token does not parse")
                    }
                }

                override fun onError(e: GetCredentialException) = reply.reject(errorCode(e), e.message ?: e.type)
            })
    }

    override fun signOut(req: Empty, reply: Reply<Empty>) {
        val a = reply.call.activity ?: return reply.reject("no_activity", "Google sign-out needs an Activity on screen")
        CredentialManager.create(a).clearCredentialStateAsync(ClearCredentialStateRequest(), null, onMain,
            object : CredentialManagerCallback<Void?, ClearCredentialException> {
                override fun onResult(result: Void?) = reply.resolve(Empty())

                override fun onError(e: ClearCredentialException) = reply.reject("failed", e.message ?: e.type)
            })
    }

    private fun errorCode(e: GetCredentialException) = when (e) {
        is GetCredentialCancellationException -> "canceled"
        is NoCredentialException -> "no_credential"
        is GetCredentialProviderConfigurationException,
        is GetCredentialUnsupportedException -> "unavailable"
        else -> "failed"
    }
}
