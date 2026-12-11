import { useState, type FormEvent } from 'react';
import { Alert, Box, Button, Paper, Stack, TextField, Typography } from '@mui/material';
import { Link, useLocation } from 'react-router-dom';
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

function TicketForm({ hash, ticket, binding }: { hash: string; ticket: string; binding: boolean }) {
  const { t, i18n } = useTranslation(namespace);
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
        const result = await request<BindingCode>('/vicar/v1/bindings/claim', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          redirect: 'error',
          body: JSON.stringify({ ticket, short_code: true }),
        });
        if (result.success && result.data) setConfirmation(result.data);
        else setErrorKey(errors[result.code ?? ''] ?? 'unavailable');
      } else {
        const result = await request<{ status: 'queued' }>('/vicar/v1/chat/whispers', {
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
              {t('commandAlternative')} <code>/vicar 确认 {confirmation.confirmation}</code>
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

export default function Vicar() {
  const { t } = useTranslation(namespace);
  const { hash } = useLocation();
  const link = /^#(whisper\.)?([A-Za-z0-9_-]{32})$/.exec(hash);
  const instructions = [
    ['/vicar 帮助', 'help'],
    ['/vicar 绑定', 'bind'],
    ['/vicar 同步', 'sync'],
    ['/vicar 确认 <8位口令>', 'confirm'],
    ['/vicar 解绑', 'unbind'],
    ['/vicar 皮肤', 'skin'],
    ['/vicar 喊话 <内容>', 'shout'],
    ['/vicar 私聊 <玩家名>', 'whisper'],
    ['/vicar qq <内容>', 'toGroup'],
  ];

  return (
    <Stack spacing={2.5} sx={{ maxWidth: 680, mx: 'auto' }}>
      <Typography component="h1" variant="h4" sx={{ fontWeight: 700 }}>{t('title')}</Typography>
      {link && <TicketForm key={hash} hash={hash} ticket={link[2]} binding={!link[1]} />}
      <Paper component="section" variant="outlined" sx={{ p: { xs: 2.5, sm: 3 } }}>
        <Typography variant="body2" color="text.secondary">{t('relayAvailability')}</Typography>
        <Box component="dl" sx={{ m: 0, mt: 2 }}>
          {instructions.map(([command, key]) => (
            <Box key={key} sx={{ py: 1.25, borderBottom: '1px solid', borderColor: 'divider', '&:last-child': { borderBottom: 0 } }}>
              <Typography component="dt" sx={{ fontFamily: 'monospace', fontWeight: 700 }}>{command}</Typography>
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
