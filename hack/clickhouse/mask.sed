# Mask every password value in text headed for a public log, keeping the rest of the line.
s#(<[Pp]assword[A-Za-z0-9_]*[^>]*>)[^<]*(</[Pp]assword[A-Za-z0-9_]*>)#\1***\2#g
s#([Pp][Aa][Ss][Ss][Ww][Oo][Rr][Dd][A-Za-z0-9_]*[ ]*[=:][ ]*)[^ ,;&"<>]+#\1***#g
s#([Pp][Aa][Ss][Ss][Ww][Oo][Rr][Dd][ ]+)'([^'\\]|\\.)*'#\1'***'#g
