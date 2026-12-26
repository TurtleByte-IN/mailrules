"""Fills the rehearsal mailbox, so that it is not empty: read, flagged, deleted-marked and look-alike emails."""
import imaplib, ssl
m = imaplib.IMAP4('127.0.0.1', 31143); c = ssl.create_default_context(); c.check_hostname = False; c.verify_mode = ssl.CERT_NONE
m.starttls(c); m.login('rehearsal@example.com', 'rehearsal'); m.create('Family')
for i, (box, flags) in enumerate([('INBOX', ''), ('INBOX', '\\Seen'), ('INBOX', '\\Deleted'), ('INBOX', '\\Flagged'), ('Family', '\\Seen'), ('Trash', '\\Deleted'), ('Trash', ''), ('"[Gmail]/All Mail"', '\\Seen')]):
    m.append(box, f'({flags})', None, f'From: a@example.com\r\nSubject: MailRules check {i} archive trash\r\nMessage-ID: <seed{i}@example.com>\r\n\r\nx\r\n'.encode())
m.logout(); print('     seeded 8 emails')
