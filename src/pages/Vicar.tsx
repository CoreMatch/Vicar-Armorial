import { useState, type FormEvent } from 'react';
import { Alert, Box, Button, Dialog, DialogActions, DialogTitle, Paper, Stack, TextField, Typography } from '@mui/material';
import { Link, useLocation, useMatch } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { getAuthToken } from '../../../../../utils/cookie';
import { request } from '../../../../../utils/api';
import { namespace } from '../i18n';

const errors: Record<string, string> = {
  botbridge_binding_expired: 'expiredBinding',
  botbridge_whisper_expired: 'expiredWhisper',
  botbridge_player_offline: 'playerOffline',
  insufficient_auth_level: 'wrongAccount',
  botbridge_capacity_reached: 'busy',
};

interface BindingCode {
  username: string;
  confirmation: string;
  expires_at: string;
}

const platforms = { qq: 'QQ', telegram: 'Telegram', discord: 'Discord' } as const;

function usePlatform() {
  const { hash } = useLocation();
  const key = hash.startsWith('#telegram.') ? 'telegram' : hash.startsWith('#discord.') ? 'discord' : 'qq';
  const { t, i18n } = useTranslation(namespace);
  return {
    key,
    api: key === 'qq' ? '/vicar/v1' : `/vicar/${key}/v1`,
    i18n,
    t: (name: string, values = {}) => t(name, { platform: platforms[key], command: key, ...values }),
  };
}

function TicketForm({ hash, ticket, binding }: { hash: string; ticket: string; binding: boolean }) {
  const { t, i18n, api } = usePlatform();
  const [text, setText] = useState('');
  const [busy, setBusy] = useState(false);
  const [errorKey, setErrorKey] = useState('');
  const [confirmation, setConfirmation] = useState<BindingCode>();
  const [sent, setSent] = useState(false);

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (busy) return;
    setBusy(true);
    setErrorKey('');
    try {
      if (binding) {
        const result = await request<BindingCode>(api + '/bindings/claim', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          redirect: 'error',
          body: JSON.stringify({ ticket, short_code: true }),
        });
        if (result.success && result.data) setConfirmation(result.data);
        else setErrorKey(errors[result.code ?? ''] ?? 'unavailable');
      } else {
        const result = await request<{ status: 'queued' }>(api + '/chat/whispers', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          redirect: 'error',
          body: JSON.stringify({ ticket, text }),
        });
        if (result.success && result.data?.status === 'queued') {
          setText('');
          setSent(true);
        } else setErrorKey(errors[result.code ?? ''] ?? 'unavailable');
      }
    } finally {
      setBusy(false);
    }
  }

  return (
    <Paper component="section" variant="outlined" sx={{ p: { xs: 2.5, sm: 3 } }}>
      <Stack component="form" spacing={2} onSubmit={submit}>
        <Typography component="h2" variant="h6">{t(binding ? 'bindingTitle' : 'whisperTitle')}</Typography>
        {errorKey && <Alert severity="error">{t(errorKey)}</Alert>}
        {confirmation ? (
          <>
            <Alert severity="info">{t('confirmInGroup', { username: confirmation.username })}</Alert>
            <Typography component="code" variant="h5" sx={{ fontFamily: 'monospace', letterSpacing: '0.15em' }}>
              {confirmation.confirmation}
            </Typography>
            <Typography variant="body2" color="text.secondary">
              {t('expiresAt', {
                time: new Date(confirmation.expires_at).toLocaleTimeString(i18n.resolvedLanguage, {
                  hour: '2-digit', minute: '2-digit', second: '2-digit',
                }),
              })}
            </Typography>
            <Typography variant="body2">
              {t('commandAlternative')} <code>{t('commands.confirm')} {confirmation.confirmation}</code>
            </Typography>
          </>
        ) : sent ? (
          <Alert severity="success">{t('queued')}</Alert>
        ) : !getAuthToken() ? (
          <Button component={Link} to={{ pathname: '/login', hash }} variant="contained" sx={{ alignSelf: 'start' }}>
            {t('signIn')}
          </Button>
        ) : (
          <>
            {binding ? <Typography color="text.secondary">{t('bindDescription')}</Typography> : (
              <TextField value={text} onChange={event => setText(event.target.value)} required autoFocus fullWidth
                label={t('whisperInput')} helperText={t('whisperPrivacy')} />
            )}
            <Button type="submit" variant="contained" disabled={busy || (!binding && (!text.trim() || [...text].length > 200))}
              sx={{ alignSelf: 'start' }}>{t(binding ? 'getCode' : 'send')}</Button>
          </>
        )}
      </Stack>
    </Paper>
  );
}

function UnlinkAccount() {
  const { t, api } = usePlatform();
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<'unlinked' | 'notLinked' | 'unavailable'>();

  async function unlink() {
    if (busy) return;
    setBusy(true);
    setResult(undefined);
    try {
      const response = await request<{ unlinked: boolean }>(api + '/bindings/me', { method: 'DELETE', redirect: 'error' });
      setResult(response.success && response.data
        ? (response.data.unlinked ? 'unlinked' : 'notLinked')
        : 'unavailable');
    } finally {
      setBusy(false);
      setConfirming(false);
    }
  }

  return (
    <Paper component="section" variant="outlined" sx={{ p: { xs: 2.5, sm: 3 } }}>
      <Stack spacing={2} alignItems="start">
        <Typography component="h2" variant="h6">{t('qqAccount')}</Typography>
        {result && <Alert severity={result === 'unavailable' ? 'error' : 'info'}>{t(result)}</Alert>}
        <Button color="error" variant="outlined" onClick={() => setConfirming(true)}>{t('unbind')}</Button>
      </Stack>
      <Dialog open={confirming} onClose={() => { if (!busy) setConfirming(false); }} aria-labelledby="vicar-unlink-title">
        <DialogTitle id="vicar-unlink-title">{t('confirmUnbind')}</DialogTitle>
        <DialogActions>
          <Button autoFocus disabled={busy} onClick={() => setConfirming(false)}>{t('cancel')}</Button>
          <Button color="error" disabled={busy} onClick={unlink}>{t('unbind')}</Button>
        </DialogActions>
      </Dialog>
    </Paper>
  );
}

export default function Vicar() {
  const standalone = useMatch('/vicar');
  const { t, key: platform } = usePlatform();
  const { hash } = useLocation();
  const link = /^#(?:(?:telegram|discord)\.)?(whisper\.)?([A-Za-z0-9_-]{32})$/.exec(hash);
  const instructions = ['help', 'bind', 'confirm', 'skin', 'shout', 'whisper', 'toGroup'];

  return (
    <Stack spacing={2.5} sx={{ maxWidth: 680, mx: 'auto' }}>
      {standalone && <Typography component="h1" variant="h4" sx={{ fontWeight: 700 }}>{t('title')}</Typography>}
      {!link && (
        <Stack direction="row" spacing={1}>
          {Object.entries(platforms).map(([key, label]) => (
            <Button key={key} component={Link} to={{ hash: key === 'qq' ? '' : `#${key}.` }}
              variant={platform === key ? 'contained' : 'outlined'}>{label}</Button>
          ))}
        </Stack>
      )}
      {link && <TicketForm key={hash} hash={hash} ticket={link[2]} binding={!link[1]} />}
      {!link && (getAuthToken() ? <UnlinkAccount key={platform} /> : (
        <Button component={Link} to={{ pathname: '/login', hash: platform === 'qq' ? '' : `#${platform}.` }} sx={{ alignSelf: 'start' }}>{t('signIn')}</Button>
      ))}
      <Paper component="section" variant="outlined" sx={{ p: { xs: 2.5, sm: 3 } }}>
        <Typography variant="body2" color="text.secondary">{t('relayAvailability')}</Typography>
        <Box component="dl" sx={{ m: 0, mt: 2 }}>
          {instructions.map(key => (
            <Box key={key} sx={{ py: 1.25, borderBottom: '1px solid', borderColor: 'divider', '&:last-child': { borderBottom: 0 } }}>
              <Typography component="dt" sx={{ fontFamily: 'monospace', fontWeight: 700 }}>{t(`commands.${key}Usage`)}</Typography>
              <Typography component="dd" variant="body2" color="text.secondary" sx={{ m: 0, mt: 0.25 }}>
                {t(key)}
              </Typography>
            </Box>
          ))}
        </Box>
      </Paper>
    </Stack>
  );
}
